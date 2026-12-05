// host_http.go
//
// host.http: an in-process HTTP client for runtime plugins.
//
// Before this existed a plugin that needed to talk to an API had to shell out
// to curl(1), which meant the binary had to be added to the plugin's `binaries`
// allow-list and the request was then bounded by nothing at all: curl would
// happily reach any host, any port, and any URL a redirect led to. The proxmox
// plugin did exactly that, and passed its API token through a curl config on
// stdin purely to keep it out of argv.
//
// This package replaces that with a single gated path. Every host.http entry
// point (get/post/put/patch/delete/head/options/request) funnels into
// callState.httpDo, and the scheme, host and port gates themselves live in
// exactly one place: httpAllow.checkURL. host.fetch — the other way a plugin
// can reach the network — consults the same httpAllow, so there is no second
// egress path to keep in step. (Eight near-identical helpers with eight copies
// of the checks is how mcphe's allow-lists drifted apart.)
//
// The allow-list is declared by the plugin manifest (`http_domains`) and may
// reference an operator option with a "$flag" entry, so a plugin can say "I
// only talk to whatever --proxmox-api-url points at" without hardcoding a
// hostname that the operator then cannot change.
package script

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// httpMaxResponseBytes bounds one response body. The body is handed to
	// plugin JS as a string, so an unbounded read is an unbounded allocation:
	// a 10 GB response from a compromised or misconfigured host would take the
	// daemon down before the plugin ever saw the data.
	httpMaxResponseBytes = 32 << 20 // 32 MiB

	// httpMaxRequestBodyBytes bounds a request body built by the plugin. Same
	// reasoning in the other direction: the plugin is trusted, but a bug that
	// grows a form in a loop should fail, not exhaust memory.
	httpMaxRequestBodyBytes = 32 << 20

	// httpMaxRedirects bounds a redirect chain. Go's default is 10; five is
	// plenty for the legitimate cases (http -> https, a moved endpoint) and
	// short enough that a redirect loop cannot hold a tool call for the whole
	// timeout.
	httpMaxRedirects = 5

	// httpDefaultTimeout applies when a request does not ask for one. It
	// matches the 30s budget the proxmox plugin used to pass to curl.
	httpDefaultTimeout = 30 * time.Second

	// httpMaxTimeout caps a plugin-requested timeout. A request is synchronous
	// and holds the plugin's VM, a request handler, and shutdown; an hour-long
	// HTTP call is a bug, not a use case.
	httpMaxTimeout = 300 * time.Second
)

// httpAllow is the resolved network policy for one plugin. It is computed once,
// at provisioner construction, from the plugin manifest plus the operator's
// option values, and then shared read-only by every call.
type httpAllow struct {
	// domains are lower-case hostnames. A request host matches one exactly or
	// as a subdomain of one.
	domains []string

	// ports are the ports those hosts may be reached on. They come from the
	// option URLs a "$flag" entry resolved to (8006 for a PVE API URL), or
	// default to 80/443 for a literal "host" entry.
	ports []string

	// methods is the permitted method set. A nil map means "the standard
	// methods", which is what a plugin that declares no http_methods gets.
	methods map[string]bool

	// allowInsecureTLS reports whether the manifest permits skipping
	// certificate verification. A request must still ask for it per call, so
	// an operator option (e.g. --proxmox-insecure-tls) stays authoritative.
	allowInsecureTLS bool
}

// httpStandardMethods is the method set a plugin gets when it declares no
// http_methods of its own.
var httpStandardMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost,
	http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// validateHTTPManifest checks a plugin's http_* declarations at load time, so a
// typo is a startup error instead of a request that mysteriously fails closed
// in the middle of a provision.
func (r *Runtime) validateHTTPManifest() error {
	declared := make(map[string]bool, len(r.Options))
	for _, o := range r.Options {
		declared[o.Flag] = true
	}
	for _, ref := range r.HTTPDomains {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return fmt.Errorf("plugin %s: http_domains contains an empty entry", r.Name)
		}
		if flag, ok := strings.CutPrefix(ref, "$"); ok {
			if !declared[flag] {
				return fmt.Errorf(
					"plugin %s: http_domains entry %q references option %q, which the plugin does not declare",
					r.Name, ref, flag,
				)
			}
			continue
		}
		if strings.Contains(ref, "://") {
			return fmt.Errorf(
				"plugin %s: http_domains entry %q must be a bare host (or host:port, or $option); "+
					"the scheme comes from the request",
				r.Name, ref,
			)
		}
		if strings.ContainsAny(ref, "/?#* ") {
			return fmt.Errorf("plugin %s: http_domains entry %q is not a valid host", r.Name, ref)
		}
	}
	for _, m := range r.HTTPMethods {
		if strings.TrimSpace(m) == "" {
			return fmt.Errorf("plugin %s: http_methods contains an empty entry", r.Name)
		}
	}
	return nil
}

// resolveHTTPAllow turns the manifest's http_* declarations into a concrete
// policy. Entries are resolved against the operator's option values, so an
// unresolvable or unset option simply contributes nothing: the gate fails
// closed rather than falling back to "allow anything".
func resolveHTTPAllow(r *Runtime, options map[string]interface{}) *httpAllow {
	allow := &httpAllow{allowInsecureTLS: r.HTTPInsecureTLS}

	for _, ref := range r.HTTPDomains {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if flag, ok := strings.CutPrefix(ref, "$"); ok {
			raw, _ := options[flag].(string)
			host, port, ok := splitOptionTarget(raw)
			if !ok {
				// The option is unset or unusable. Contributing no domain is
				// the safe outcome; the plugin gets a clear error on first use.
				continue
			}
			allow.domains = append(allow.domains, host)
			allow.ports = appendUnique(allow.ports, port)
			continue
		}
		host, port, err := net.SplitHostPort(ref)
		if err != nil {
			host, port = ref, ""
		}
		allow.domains = append(allow.domains, strings.ToLower(host))
		if port != "" {
			allow.ports = appendUnique(allow.ports, port)
		} else {
			allow.ports = appendUnique(allow.ports, "80", "443")
		}
	}

	if len(r.HTTPMethods) > 0 {
		allow.methods = make(map[string]bool, len(r.HTTPMethods))
		for _, m := range r.HTTPMethods {
			allow.methods[strings.ToUpper(strings.TrimSpace(m))] = true
		}
	}
	return allow
}

// splitOptionTarget extracts host and port from an option value that names a
// network target. It accepts a full URL ("https://pve.example:8006") and a
// bare "host:port" / "host", because operators write both.
func splitOptionTarget(raw string) (host, port string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname()), effectivePort(u), true
	}
	// No scheme: treat it as host[:port].
	if h, p, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(h), p, true
	}
	if !strings.ContainsAny(raw, "/?# ") {
		return strings.ToLower(raw), "443", true
	}
	return "", "", false
}

// effectivePort returns the port a URL names, defaulted from its scheme.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return "443"
}

func appendUnique(list []string, values ...string) []string {
	for _, v := range values {
		if v == "" {
			continue
		}
		seen := false
		for _, existing := range list {
			if existing == v {
				seen = true
				break
			}
		}
		if !seen {
			list = append(list, v)
		}
	}
	return list
}

// enabled reports whether the plugin may use host.http at all.
func (a *httpAllow) enabled() bool { return a != nil && len(a.domains) > 0 }

// methodAllowed reports whether method may be used.
func (a *httpAllow) methodAllowed(method string) bool {
	if a.methods == nil {
		for _, m := range httpStandardMethods {
			if m == method {
				return true
			}
		}
		return false
	}
	return a.methods[method]
}

// checkURL applies the scheme, host and port gates to one URL. It is called for
// the URL the plugin asked for and again for every redirect hop: without the
// second call net/http would follow a redirect to any host at all, and a single
// open redirect on an allow-listed host would reach the daemon's own API on
// 127.0.0.1 or a cloud metadata endpoint.
func (a *httpAllow) checkURL(u *url.URL) error {
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("scheme %q is not supported (only http and https)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("URL has no host")
	}
	matched := false
	for _, d := range a.domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			matched = true
			break
		}
	}
	if !matched {
		return fmt.Errorf("host %q is not in this plugin's http_domains", host)
	}
	port := effectivePort(u)
	for _, p := range a.ports {
		if p == port {
			return nil
		}
	}
	return fmt.Errorf("port %s on %q is not allowed for this plugin", port, host)
}

// --- transports ---

var (
	httpTransportOnce     sync.Once
	httpTransportSecure   *http.Transport
	httpTransportInsecure *http.Transport
)

// transportFor returns the shared transport, verifying certificates unless the
// caller explicitly asked otherwise. The insecure transport exists only for
// endpoints that cannot present a valid certificate (Proxmox ships a self-signed
// one on 8006), and a plugin has to declare http_insecure_tls in its manifest
// before a request may select it.
func transportFor(insecure bool) *http.Transport {
	httpTransportOnce.Do(func() {
		base := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		httpTransportSecure = base
		insecureCopy := base.Clone()
		//nolint:gosec // opt-in per plugin, declared in the manifest and logged
		insecureCopy.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		httpTransportInsecure = insecureCopy
	})
	if insecure {
		return httpTransportInsecure
	}
	return httpTransportSecure
}

// --- request plumbing ---

// httpRequest is one request, already extracted from the JS options object.
type httpRequest struct {
	method      string
	url         string
	headers     map[string]string
	body        string
	timeout     time.Duration
	insecureTLS bool
}

// httpRequestFromOptions builds a request from the single options object that
// host.http.request takes. Unknown keys are rejected rather than ignored: a
// typo in "headers" silently dropping authentication is exactly the failure
// mode that wasted hours on the mcphe side.
func httpRequestFromOptions(opts map[string]interface{}) (httpRequest, error) {
	if opts == nil {
		return httpRequest{}, fmt.Errorf("host.http.request: an options object is required")
	}
	req := httpRequest{method: http.MethodGet, timeout: httpDefaultTimeout}

	rawURL, ok := opts["url"].(string)
	if !ok || strings.TrimSpace(rawURL) == "" {
		return httpRequest{}, fmt.Errorf("host.http.request: url is required and must be a string")
	}
	req.url = strings.TrimSpace(rawURL)

	if v, ok := opts["method"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return httpRequest{}, fmt.Errorf("host.http.request: method must be a string")
		}
		if strings.TrimSpace(s) != "" {
			req.method = strings.ToUpper(strings.TrimSpace(s))
		}
	}

	headers, err := headersFromOptions(opts["headers"])
	if err != nil {
		return httpRequest{}, err
	}
	req.headers = headers

	body, err := bodyToString(opts["body"])
	if err != nil {
		return httpRequest{}, err
	}
	req.body = body

	if v, ok := opts["timeout_seconds"]; ok && v != nil {
		d, err := timeoutFromJS(v)
		if err != nil {
			return httpRequest{}, err
		}
		req.timeout = d
	}

	if v, ok := opts["insecure_tls"]; ok && v != nil {
		b, ok := v.(bool)
		if !ok {
			return httpRequest{}, fmt.Errorf("host.http.request: insecure_tls must be a boolean")
		}
		req.insecureTLS = b
	}

	for k := range opts {
		switch k {
		case "url", "method", "headers", "body", "timeout_seconds", "insecure_tls":
		default:
			return httpRequest{}, fmt.Errorf("host.http.request: unknown option %q", k)
		}
	}
	return req, nil
}

// headersFromOptions converts a flat JS object of header name -> string. A
// nested {"headers": {...}} object is refused with an explanation instead of
// being silently dropped.
func headersFromOptions(v interface{}) (map[string]string, error) {
	out := map[string]string{}
	if v == nil {
		return out, nil
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("host.http: headers must be a flat object of name -> string")
	}
	for k, hv := range m {
		if strings.EqualFold(k, "headers") {
			if _, nested := hv.(map[string]interface{}); nested {
				return nil, fmt.Errorf("host.http: pass headers flat as {\"Name\": \"value\"}, not nested under a \"headers\" key")
			}
		}
		s, ok := hv.(string)
		if !ok {
			return nil, fmt.Errorf("host.http: header %q must be a string", k)
		}
		if strings.ContainsAny(k, ":\r\n") || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("host.http: header name %q is malformed", k)
		}
		if strings.ContainsAny(s, "\r\n") {
			return nil, fmt.Errorf("host.http: value for header %q contains a newline", k)
		}
		out[k] = s
	}
	return out, nil
}

// bodyToString renders a JS body as the string to send: strings pass through,
// objects and arrays are JSON-encoded, everything else is stringified.
func bodyToString(v interface{}) (string, error) {
	switch b := v.(type) {
	case nil:
		return "", nil
	case string:
		return b, nil
	case map[string]interface{}, []interface{}:
		raw, err := json.Marshal(b)
		if err != nil {
			return "", fmt.Errorf("host.http: failed to encode body: %w", err)
		}
		return string(raw), nil
	default:
		return fmt.Sprint(b), nil
	}
}

// timeoutFromJS converts a JS number of seconds into a bounded duration.
func timeoutFromJS(v interface{}) (time.Duration, error) {
	var seconds float64
	switch n := v.(type) {
	case int64:
		seconds = float64(n)
	case int:
		seconds = float64(n)
	case float64:
		seconds = n
	default:
		return 0, fmt.Errorf("host.http: timeout_seconds must be a number")
	}
	if seconds <= 0 {
		return httpDefaultTimeout, nil
	}
	d := time.Duration(seconds * float64(time.Second))
	if d > httpMaxTimeout {
		return httpMaxTimeout, nil
	}
	return d, nil
}

// httpDo performs one request through the gate. This is the only place that
// talks to the network on a plugin's behalf.
func (c *callState) httpDo(req httpRequest) (map[string]interface{}, error) {
	allow := c.http
	if !allow.enabled() {
		return nil, fmt.Errorf(
			"host.http is not enabled for this plugin: declare http_domains in the plugin manifest " +
				"(a \"$flag\" entry resolves to the host of that option's value)",
		)
	}

	if req.method == "" {
		req.method = http.MethodGet
	}
	if !allow.methodAllowed(req.method) {
		c.log(1, "host.http: blocked method "+req.method+" (not in http_methods)")
		return nil, fmt.Errorf("method %s is not allowed for this plugin", req.method)
	}

	parsed, err := url.Parse(req.url)
	if err != nil {
		// The parse error quotes the input, which may carry a credential.
		c.log(1, "host.http: invalid URL")
		return nil, fmt.Errorf("host.http: invalid URL")
	}
	if err := allow.checkURL(parsed); err != nil {
		c.log(1, "host.http: blocked "+req.method+" "+parsed.Host+": "+err.Error())
		return nil, fmt.Errorf("host.http: %w", err)
	}

	if len(req.body) > httpMaxRequestBodyBytes {
		return nil, fmt.Errorf("host.http: request body exceeds the %d byte limit", httpMaxRequestBodyBytes)
	}

	if req.insecureTLS && !allow.allowInsecureTLS {
		return nil, fmt.Errorf(
			"host.http: insecure_tls was requested but this plugin does not declare http_insecure_tls",
		)
	}
	if req.insecureTLS {
		c.log(1, "host.http: TLS certificate verification is DISABLED for "+parsed.Host)
	}

	var bodyReader io.Reader
	if req.body != "" {
		bodyReader = strings.NewReader(req.body)
	}

	httpReq, err := http.NewRequestWithContext(c.requestContext(), req.method, req.url, bodyReader)
	if err != nil {
		c.log(1, "host.http: failed to build request: "+err.Error())
		return nil, fmt.Errorf("host.http: %w", err)
	}
	for k, v := range req.headers {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", "mcwsd/1.0")
	}

	client := &http.Client{
		Timeout:   req.timeout,
		Transport: transportFor(req.insecureTLS),
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= httpMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", httpMaxRedirects)
			}
			if err := allow.checkURL(next.URL); err != nil {
				return fmt.Errorf("redirect to %q is not allowed: %w", next.URL.Host, err)
			}
			return nil
		},
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		c.log(1, "host.http: "+req.method+" "+parsed.Host+" failed after "+
			time.Since(start).Round(time.Millisecond).String()+": "+err.Error())
		return nil, fmt.Errorf("host.http: %w", err)
	}
	defer resp.Body.Close()

	body, err := readBounded(resp.Body)
	if err != nil {
		c.log(1, "host.http: failed to read response body: "+err.Error())
		return nil, fmt.Errorf("host.http: %w", err)
	}

	headers := make(map[string]interface{}, len(resp.Header))
	for k, v := range resp.Header {
		headers[k] = v
	}

	// Info (2), not Error (3): a completed request is normal operation. host.log
	// maps 3 and above to the error channel.
	c.log(2, fmt.Sprintf("host.http: %s %s -> %d (%s)",
		req.method, parsed.Host, resp.StatusCode, time.Since(start).Round(time.Millisecond)))

	return map[string]interface{}{
		"status":  int64(resp.StatusCode),
		"headers": headers,
		"body":    string(body),
	}, nil
}

// requestContext returns the call's context, never nil, so a cancelled request
// also cancels its in-flight HTTP call.
func (c *callState) requestContext() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// readBounded reads at most httpMaxResponseBytes and reports an overrun as an
// error rather than returning a silently truncated body: a plugin that acted on
// half a response would be worse off than one that got a clear failure.
func readBounded(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, httpMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > httpMaxResponseBytes {
		return nil, fmt.Errorf("response body exceeds the %d byte limit", httpMaxResponseBytes)
	}
	return data, nil
}

// httpNamespace builds the host.http object handed to a plugin.
func (c *callState) httpNamespace() map[string]interface{} {
	// do is the one path every convenience wrapper takes.
	do := func(method, urlStr string, headers interface{}, body interface{}) (map[string]interface{}, error) {
		h, err := headersFromOptions(headers)
		if err != nil {
			return nil, err
		}
		b, err := bodyToString(body)
		if err != nil {
			return nil, err
		}
		return c.httpDo(httpRequest{
			method:  method,
			url:     urlStr,
			headers: h,
			body:    b,
			timeout: httpDefaultTimeout,
		})
	}

	return map[string]interface{}{
		"request": func(opts map[string]interface{}) (map[string]interface{}, error) {
			req, err := httpRequestFromOptions(opts)
			if err != nil {
				return nil, err
			}
			return c.httpDo(req)
		},
		"get": func(urlStr string, headers map[string]interface{}) (map[string]interface{}, error) {
			return do(http.MethodGet, urlStr, headers, nil)
		},
		"head": func(urlStr string, headers map[string]interface{}) (map[string]interface{}, error) {
			return do(http.MethodHead, urlStr, headers, nil)
		},
		"options": func(urlStr string, headers map[string]interface{}) (map[string]interface{}, error) {
			return do(http.MethodOptions, urlStr, headers, nil)
		},
		"delete": func(urlStr string, headers map[string]interface{}) (map[string]interface{}, error) {
			return do(http.MethodDelete, urlStr, headers, nil)
		},
		"post": func(urlStr string, headers map[string]interface{}, body interface{}) (map[string]interface{}, error) {
			return do(http.MethodPost, urlStr, headers, body)
		},
		"put": func(urlStr string, headers map[string]interface{}, body interface{}) (map[string]interface{}, error) {
			return do(http.MethodPut, urlStr, headers, body)
		},
		"patch": func(urlStr string, headers map[string]interface{}, body interface{}) (map[string]interface{}, error) {
			return do(http.MethodPatch, urlStr, headers, body)
		},
	}
}

package main

import (
	"net"
	"testing"
)

// listenAddress must bracket IPv6 literals. A bare "::1:8080" is not a valid
// listen address, so the daemon accepted --bind ::1 and then failed to listen.
func TestListenAddress(t *testing.T) {
	cases := []struct {
		bind string
		port int
		want string
	}{
		{"127.0.0.1", 8080, "127.0.0.1:8080"},
		{"0.0.0.0", 80, "0.0.0.0:80"},
		{"", 8080, ":8080"},
		{"::1", 8080, "[::1]:8080"},
		{"::", 443, "[::]:443"},
		{"fe80::1", 9000, "[fe80::1]:9000"},
	}
	for _, c := range cases {
		if got := listenAddress(c.bind, c.port); got != c.want {
			t.Errorf("listenAddress(%q, %d) = %q, want %q", c.bind, c.port, got, c.want)
		}
	}

	// The real check: the result must be a usable listen address for an IPv6
	// bind, which the old fmt.Sprintf("%s:%d") form was not.
	if _, err := net.ResolveTCPAddr("tcp", listenAddress("::1", 8080)); err != nil {
		t.Fatalf("IPv6 listen address does not resolve: %v", err)
	}
}

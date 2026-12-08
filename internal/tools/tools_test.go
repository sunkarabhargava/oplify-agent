package tools

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oplify/oplify-agent/internal/store"
)

func TestIsBlockedIP(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true},
		{"169.254.169.254", true}, // OCI metadata IP
		{"10.0.0.5", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"100.64.0.1", true}, // CGNAT
		{"::1", true},
		{"fe80::1", true},
		{"fc00::1", true},
		{"1.1.1.1", false},
		{"8.8.8.8", false},
		{"2606:4700:4700::1111", false},
	}
	for _, tc := range cases {
		ip := net.ParseIP(tc.ip)
		if got := IsBlockedIP(ip); got != tc.blocked {
			t.Errorf("IsBlockedIP(%s) = %v, want %v", tc.ip, got, tc.blocked)
		}
	}
}

func TestFetchURLBlocksLoopbackAndMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret local data"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "tools.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := NewRegistry(st, "", "")
	out := reg.Execute(context.Background(), 1, "fetch_url", `{"url":"`+srv.URL+`"}`)
	if !strings.Contains(out, "blocked target IP") {
		t.Fatalf("expected SSRF block on loopback test server, got: %s", out)
	}

	metaOut := reg.Execute(context.Background(), 1, "fetch_url", `{"url":"http://169.254.169.254/opc/v2/instance/"}`)
	if !strings.Contains(metaOut, "blocked target IP") {
		t.Fatalf("expected SSRF block on OCI metadata IP, got: %s", metaOut)
	}
}

func TestExtractHTMLText(t *testing.T) {
	raw := []byte(`<html><head><style>body{color:red}</style><script>alert(1)</script></head><body><h1>Hello</h1><p>World</p></body></html>`)
	got := collapseWhitespace(ExtractHTMLText(raw))
	if got != "Hello World" {
		t.Fatalf("expected 'Hello World', got %q", got)
	}
}

package tools

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oplify/oplify-agent/internal/config"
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

func TestEmailSendToolDefinitionAndSanitization(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "email.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := NewRegistry(st, "", "")
	for _, d := range reg.Definitions() {
		if d.Function.Name == "email_send" {
			t.Fatal("email_send should not be exposed when unconfigured")
		}
	}

	var gotSubj, gotBody string
	reg.SetEmail(config.EmailConfig{
		SMTPHost: "smtp.gmail.com",
		SMTPPort: 587,
		SMTPUser: "me@gmail.com",
		SMTPPass: "abcd1234abcd1234",
		EmailTo:  "me@gmail.com",
	})
	reg.sendEmailFn = func(_ context.Context, _ config.EmailConfig, subject, body string) error {
		gotSubj = subject
		gotBody = body
		return nil
	}

	found := false
	for _, d := range reg.Definitions() {
		if d.Function.Name == "email_send" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected email_send in Definitions when configured")
	}

	out := reg.Execute(context.Background(), 1, "email_send", `{"subject":"Daily\r\nBcc: evil@attacker.com","body":"Hello from agent"}`)
	if !strings.Contains(out, "email sent to me@gmail.com") {
		t.Fatalf("unexpected output: %s", out)
	}
	if strings.ContainsAny(gotSubj, "\r\n") {
		t.Fatalf("subject still contains CR/LF: %q", gotSubj)
	}
	if gotBody != "Hello from agent" {
		t.Fatalf("unexpected body: %q", gotBody)
	}

	rawMsg := string(buildRFC5322Message("me@gmail.com", "me@gmail.com", "Daily\r\nSubject: Evil", "Body"))
	if strings.Contains(rawMsg, "Subject: Daily\r\nSubject: Evil") {
		t.Fatalf("RFC5322 header injection not sanitized: %s", rawMsg)
	}
}

func TestEmailSendViaResendHTTPS(t *testing.T) {
	var authHeader string
	var payload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"email_123"}`))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "resend.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := NewRegistry(st, "", "")
	reg.resendURL = srv.URL
	reg.SetEmail(config.EmailConfig{
		ResendAPIKey: "re_test_key",
		EmailFrom:    "Oplify Agent <onboarding@resend.dev>",
		EmailTo:      "user@gmail.com",
	})

	out := reg.Execute(context.Background(), 1, "email_send", `{"subject":"Test Subject","body":"Hello via Resend"}`)
	if !strings.Contains(out, "email sent to user@gmail.com") {
		t.Fatalf("expected success output, got %s", out)
	}
	if authHeader != "Bearer re_test_key" {
		t.Fatalf("unexpected auth header: %q", authHeader)
	}
	if payload["subject"] != "Test Subject" || payload["text"] != "Hello via Resend" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	htmlBody, _ := payload["html"].(string)
	if !strings.Contains(htmlBody, "Oplify Agent") || !strings.Contains(htmlBody, "Hello via Resend") {
		t.Fatalf("expected styled HTML body in Resend payload, got: %q", htmlBody)
	}
}

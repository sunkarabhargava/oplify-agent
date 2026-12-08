package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/oplify/oplify-agent/internal/config"
	"github.com/oplify/oplify-agent/internal/format"
)

const defaultResendEndpoint = "https://api.resend.com/emails"

func (r *Registry) execEmailSend(ctx context.Context, argsJSON string) string {
	if !r.emailCfg.Enabled() {
		return "error: email is not configured (set RESEND_API_KEY + EMAIL_TO, or SMTP_USER + SMTP_PASS in .env)"
	}

	var args struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return fmt.Sprintf("error: invalid arguments: %v", err)
	}

	subject := sanitizeHeader(args.Subject)
	body := strings.TrimSpace(args.Body)
	if subject == "" || body == "" {
		return "error: subject and body are required"
	}

	if err := r.sendEmailFn(ctx, r.emailCfg, subject, body); err != nil {
		return fmt.Sprintf("error: send email failed: %v", err)
	}
	return fmt.Sprintf("email sent to %s (subject: %q)", r.emailCfg.EmailTo, subject)
}

func (r *Registry) sendEmailDefault(ctx context.Context, cfg config.EmailConfig, subject, body string) error {
	if cfg.ResendEnabled() {
		endpoint := r.resendURL
		if endpoint == "" {
			endpoint = defaultResendEndpoint
		}
		return sendResend(ctx, r.apiClient, endpoint, cfg, subject, body)
	}
	return sendSMTP(ctx, cfg, subject, body)
}

func sendResend(ctx context.Context, client *http.Client, endpoint string, cfg config.EmailConfig, subject, body string) error {
	from := sanitizeHeader(cfg.EmailFrom)
	if from == "" {
		from = "Oplify Agent <onboarding@resend.dev>"
	}
	payload, err := json.Marshal(map[string]any{
		"from":    from,
		"to":      []string{cfg.EmailTo},
		"subject": sanitizeHeader(subject),
		"html":    format.MarkdownToEmailHTML(subject, body),
		"text":    body,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.ResendAPIKey)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("resend request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("resend HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func sanitizeHeader(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func buildRFC5322Message(from, to, subject, body string) []byte {
	cleanFrom := sanitizeHeader(from)
	cleanTo := sanitizeHeader(to)
	cleanSubj := sanitizeHeader(subject)
	htmlBody := format.MarkdownToEmailHTML(cleanSubj, body)
	boundary := "oplify-alt-boundary-9f3c"
	msg := fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=%q\r\n\r\n"+
			"--%s\r\nContent-Type: text/plain; charset=\"UTF-8\"\r\n\r\n%s\r\n\r\n"+
			"--%s\r\nContent-Type: text/html; charset=\"UTF-8\"\r\n\r\n%s\r\n\r\n--%s--\r\n",
		cleanFrom, cleanTo, cleanSubj, boundary,
		boundary, body,
		boundary, htmlBody, boundary,
	)
	return []byte(msg)
}

func sendSMTP(ctx context.Context, cfg config.EmailConfig, subject, body string) error {
	addr := net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort))
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	tlsCfg := &tls.Config{ServerName: cfg.SMTPHost, MinVersion: tls.VersionTLS12}
	var client *smtp.Client
	if cfg.SMTPPort == 465 {
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return fmt.Errorf("tls handshake: %w", err)
		}
		client, err = smtp.NewClient(tlsConn, cfg.SMTPHost)
		if err != nil {
			_ = tlsConn.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
	} else {
		client, err = smtp.NewClient(conn, cfg.SMTPHost)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return fmt.Errorf("starttls: %w", err)
		}
	}
	defer client.Close()

	auth := smtp.PlainAuth("", cfg.SMTPUser, cfg.SMTPPass, cfg.SMTPHost)
	if err := client.Auth(auth); err != nil {
		return fmt.Errorf("smtp auth: %w", err)
	}
	if err := client.Mail(cfg.SMTPUser); err != nil {
		return fmt.Errorf("MAIL FROM: %w", err)
	}
	if err := client.Rcpt(cfg.EmailTo); err != nil {
		return fmt.Errorf("RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("DATA: %w", err)
	}
	if _, err := w.Write(buildRFC5322Message(cfg.SMTPUser, cfg.EmailTo, subject, body)); err != nil {
		_ = w.Close()
		return fmt.Errorf("write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close body: %w", err)
	}
	return client.Quit()
}

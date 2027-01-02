// Package mail defines the email delivery boundary and provider adapters for user-service.
package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// VerificationEmail contains the data required to render and send an email
// verification challenge. Callers must never log VerifyURL.
type VerificationEmail struct {
	ToEmail   string    `json:"to_email"`
	Username  string    `json:"username"`
	VerifyURL string    `json:"verify_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// EmailChangedNotice contains the data required to notify a user's previous
// email address after an email change has been confirmed.
type EmailChangedNotice struct {
	ToEmail   string    `json:"to_email"`
	Username  string    `json:"username"`
	ChangedAt time.Time `json:"changed_at"`
}

// Sender is the narrow delivery boundary used by email verification and
// email-change flows.
type Sender interface {
	SendVerification(ctx context.Context, msg VerificationEmail) error
	SendEmailChangedNotice(ctx context.Context, msg EmailChangedNotice) error
}

// Config configures the mail provider selected by NewSenderFromEnv.
type Config struct {
	Provider string
	From     string
	SinkDir  string
	SMTPAddr string
	SMTPUser string
	SMTPPass string
	APIURL   string
	APIKey   string
}

// ConfigFromEnv reads mail configuration from environment variables with local-dev defaults.
func ConfigFromEnv() Config {
	return Config{
		Provider: envOr("MAIL_PROVIDER", "sink"),
		From:     envOr("MAIL_FROM", "noreply@galaxify.local"),
		SinkDir:  envOr("MAIL_SINK_DIR", ".mail-sink"),
		SMTPAddr: envOr("MAIL_SMTP_ADDR", "localhost:1025"),
		SMTPUser: os.Getenv("MAIL_SMTP_USER"),
		SMTPPass: os.Getenv("MAIL_SMTP_PASS"),
		APIURL:   os.Getenv("MAIL_API_URL"),
		APIKey:   os.Getenv("MAIL_API_KEY"),
	}
}

// NewSenderFromConfig constructs a Sender from Config.
func NewSenderFromConfig(cfg Config) (Sender, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = "sink"
	}
	from := strings.TrimSpace(cfg.From)
	if from == "" {
		from = "noreply@galaxify.local"
	}

	switch provider {
	case "sink":
		dir := strings.TrimSpace(cfg.SinkDir)
		if dir == "" {
			dir = ".mail-sink"
		}
		return NewLocalSink(dir), nil
	case "smtp":
		addr := strings.TrimSpace(cfg.SMTPAddr)
		if addr == "" {
			return nil, errors.New("mail: MAIL_SMTP_ADDR is required for smtp provider")
		}
		return NewSMTPSender(addr, from, cfg.SMTPUser, cfg.SMTPPass), nil
	case "http":
		apiURL := strings.TrimSpace(cfg.APIURL)
		if apiURL == "" {
			return nil, errors.New("mail: MAIL_API_URL is required for http provider")
		}
		return NewHTTPSender(apiURL, cfg.APIKey, from, nil), nil
	default:
		return nil, fmt.Errorf("mail: unsupported MAIL_PROVIDER %q", cfg.Provider)
	}
}

// NewSenderFromEnv constructs a Sender using environment variables.
func NewSenderFromEnv() (Sender, error) {
	return NewSenderFromConfig(ConfigFromEnv())
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// MemorySink is an in-memory thread-safe Sender for unit and integration tests.
type MemorySink struct {
	mu        sync.Mutex
	messages  []VerificationEmail
	notices   []EmailChangedNotice
	err       error
	noticeErr error
}

// NewMemorySink creates an empty MemorySink.
func NewMemorySink() *MemorySink {
	return &MemorySink{}
}

// SetError configures MemorySink to fail subsequent SendVerification and
// SendEmailChangedNotice calls with err.
func (s *MemorySink) SetError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// SetNoticeError configures MemorySink to fail subsequent SendEmailChangedNotice
// calls with err independently of SendVerification.
func (s *MemorySink) SetNoticeError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noticeErr = err
}

// SendVerification records msg or returns the configured error.
func (s *MemorySink) SendVerification(ctx context.Context, msg VerificationEmail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.messages = append(s.messages, msg)
	return nil
}

// SendEmailChangedNotice records msg or returns the configured error.
func (s *MemorySink) SendEmailChangedNotice(ctx context.Context, msg EmailChangedNotice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noticeErr != nil {
		return s.noticeErr
	}
	if s.err != nil {
		return s.err
	}
	s.notices = append(s.notices, msg)
	return nil
}

// Messages returns a snapshot copy of all recorded verification messages.
func (s *MemorySink) Messages() []VerificationEmail {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]VerificationEmail, len(s.messages))
	copy(out, s.messages)
	return out
}

// Notices returns a snapshot copy of all recorded email-changed notices.
func (s *MemorySink) Notices() []EmailChangedNotice {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]EmailChangedNotice, len(s.notices))
	copy(out, s.notices)
	return out
}

// Reset clears all recorded messages, notices, and any configured errors.
func (s *MemorySink) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = nil
	s.notices = nil
	s.err = nil
	s.noticeErr = nil
}

// LocalSink writes verification emails as JSON files into a local directory.
type LocalSink struct {
	dir string
}

// NewLocalSink creates a LocalSink writing to dir.
func NewLocalSink(dir string) *LocalSink {
	return &LocalSink{dir: dir}
}

// SendVerification persists msg as a JSON file in LocalSink's directory.
func (s *LocalSink) SendVerification(ctx context.Context, msg VerificationEmail) error {
	return s.writeJSON(ctx, "", msg)
}

// SendEmailChangedNotice persists msg as a JSON file in LocalSink's directory.
func (s *LocalSink) SendEmailChangedNotice(ctx context.Context, msg EmailChangedNotice) error {
	return s.writeJSON(ctx, "notice-", msg)
}

func (s *LocalSink) writeJSON(ctx context.Context, prefix string, msg any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("mail: create sink directory: %w", err)
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("mail: generate sink filename: %w", err)
	}
	name := fmt.Sprintf("%s%d-%s.json", prefix, time.Now().UTC().UnixNano(), hex.EncodeToString(suffix))
	payload, err := json.MarshalIndent(msg, "", "  ")
	if err != nil {
		return fmt.Errorf("mail: marshal sink payload: %w", err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, name), payload, 0o600); err != nil {
		return fmt.Errorf("mail: write sink file: %w", err)
	}
	return nil
}

// SMTPSender delivers verification emails via an SMTP relay (e.g. Mailpit/MailHog).
type SMTPSender struct {
	addr     string
	from     string
	user     string
	pass     string
	sendMail func(addr string, a smtp.Auth, from string, to []string, msg []byte) error
}

// NewSMTPSender creates an SMTPSender targeting addr.
func NewSMTPSender(addr, from, user, pass string) *SMTPSender {
	return &SMTPSender{
		addr:     addr,
		from:     from,
		user:     user,
		pass:     pass,
		sendMail: smtp.SendMail,
	}
}

// SendVerification sends a plain-text verification email over SMTP.
func (s *SMTPSender) SendVerification(ctx context.Context, msg VerificationEmail) error {
	return s.sendPlainText(ctx, msg.ToEmail, "Verify your Galaxify email", formatVerificationBody(msg))
}

// SendEmailChangedNotice sends a plain-text security notice to the previous email over SMTP.
func (s *SMTPSender) SendEmailChangedNotice(ctx context.Context, msg EmailChangedNotice) error {
	return s.sendPlainText(ctx, msg.ToEmail, "Your Galaxify email address was changed", formatEmailChangedBody(msg))
}

func (s *SMTPSender) sendPlainText(ctx context.Context, toEmail, subject, body string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var auth smtp.Auth
	if s.user != "" || s.pass != "" {
		host := s.addr
		if h, _, ok := strings.Cut(s.addr, ":"); ok {
			host = h
		}
		auth = smtp.PlainAuth("", s.user, s.pass, host)
	}
	raw := fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s",
		s.from, toEmail, subject, body,
	)
	if err := s.sendMail(s.addr, auth, s.from, []string{toEmail}, []byte(raw)); err != nil {
		return fmt.Errorf("mail: smtp delivery failed: %w", err)
	}
	return nil
}

// HTTPSender delivers verification emails to a configurable HTTP provider endpoint.
type HTTPSender struct {
	apiURL string
	apiKey string
	from   string
	client *http.Client
}

// NewHTTPSender creates an HTTPSender posting JSON payloads to apiURL.
func NewHTTPSender(apiURL, apiKey, from string, client *http.Client) *HTTPSender {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &HTTPSender{
		apiURL: apiURL,
		apiKey: apiKey,
		from:   from,
		client: client,
	}
}

type httpPayload struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Subject   string `json:"subject"`
	Text      string `json:"text"`
	Username  string `json:"username"`
	VerifyURL string `json:"verify_url,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	ChangedAt string `json:"changed_at,omitempty"`
}

// SendVerification posts the verification email payload to the configured HTTP endpoint.
func (s *HTTPSender) SendVerification(ctx context.Context, msg VerificationEmail) error {
	return s.postPayload(ctx, httpPayload{
		From:      s.from,
		To:        msg.ToEmail,
		Subject:   "Verify your Galaxify email",
		Text:      formatVerificationBody(msg),
		Username:  msg.Username,
		VerifyURL: msg.VerifyURL,
		ExpiresAt: msg.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// SendEmailChangedNotice posts the email-changed security notice to the configured HTTP endpoint.
func (s *HTTPSender) SendEmailChangedNotice(ctx context.Context, msg EmailChangedNotice) error {
	return s.postPayload(ctx, httpPayload{
		From:      s.from,
		To:        msg.ToEmail,
		Subject:   "Your Galaxify email address was changed",
		Text:      formatEmailChangedBody(msg),
		Username:  msg.Username,
		ChangedAt: msg.ChangedAt.UTC().Format(time.RFC3339),
	})
}

func (s *HTTPSender) postPayload(ctx context.Context, payload httpPayload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("mail: marshal http payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("mail: build http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("mail: http delivery failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mail: http provider returned status %d", resp.StatusCode)
	}
	return nil
}

func formatVerificationBody(msg VerificationEmail) string {
	return fmt.Sprintf(
		"Hello %s,\n\nVerify your email address by visiting:\n%s\n\nThis link expires at %s.\n",
		msg.Username,
		msg.VerifyURL,
		msg.ExpiresAt.UTC().Format(time.RFC3339),
	)
}

func formatEmailChangedBody(msg EmailChangedNotice) string {
	return fmt.Sprintf(
		"Hello %s,\n\nYour Galaxify account email address was changed at %s.\n\nIf you did not authorize this change, please contact support immediately.\n",
		msg.Username,
		msg.ChangedAt.UTC().Format(time.RFC3339),
	)
}

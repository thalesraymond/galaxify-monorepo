package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleEmail() VerificationEmail {
	return VerificationEmail{
		ToEmail:   "pilot@example.com",
		Username:  "spacecadet",
		VerifyURL: "https://galaxify.test/verify-email?token=secret-raw-token",
		ExpiresAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	}
}

func TestMemorySink(t *testing.T) {
	sink := NewMemorySink()
	msg := sampleEmail()

	if err := sink.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := sink.Messages()
	if len(got) != 1 || got[0].ToEmail != msg.ToEmail || got[0].VerifyURL != msg.VerifyURL {
		t.Fatalf("got messages %+v, want [%+v]", got, msg)
	}

	wantErr := errors.New("boom")
	sink.SetError(wantErr)
	if err := sink.SendVerification(context.Background(), msg); !errors.Is(err, wantErr) {
		t.Fatalf("got err %v, want %v", err, wantErr)
	}

	sink.Reset()
	if len(sink.Messages()) != 0 {
		t.Fatalf("expected empty messages after reset")
	}
	if err := sink.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("expected nil error after reset, got %v", err)
	}
}

func TestLocalSink(t *testing.T) {
	dir := t.TempDir()
	sink := NewLocalSink(dir)
	msg := sampleEmail()

	if err := sink.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("SendVerification: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d files, want 1", len(entries))
	}

	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var decoded VerificationEmail
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.ToEmail != msg.ToEmail || decoded.VerifyURL != msg.VerifyURL || decoded.Username != msg.Username {
		t.Fatalf("decoded = %+v, want %+v", decoded, msg)
	}
}

func TestSMTPSender(t *testing.T) {
	var capturedTo []string
	var capturedMsg string
	sender := NewSMTPSender("localhost:1025", "noreply@galaxify.local", "", "")
	sender.sendMail = func(addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
		if addr != "localhost:1025" || from != "noreply@galaxify.local" {
			t.Fatalf("unexpected addr=%q from=%q", addr, from)
		}
		capturedTo = to
		capturedMsg = string(msg)
		return nil
	}

	msg := sampleEmail()
	if err := sender.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("SendVerification: %v", err)
	}
	if len(capturedTo) != 1 || capturedTo[0] != msg.ToEmail {
		t.Fatalf("capturedTo = %v, want [%s]", capturedTo, msg.ToEmail)
	}
	if !strings.Contains(capturedMsg, msg.VerifyURL) {
		t.Fatalf("expected SMTP body to contain VerifyURL")
	}
}

func TestHTTPSender(t *testing.T) {
	var gotAuth string
	var gotBody httpPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sender := NewHTTPSender(srv.URL, "secret-api-key", "noreply@galaxify.local", srv.Client())
	msg := sampleEmail()
	if err := sender.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("SendVerification: %v", err)
	}
	if gotAuth != "Bearer secret-api-key" {
		t.Fatalf("Authorization = %q, want Bearer secret-api-key", gotAuth)
	}
	if gotBody.To != msg.ToEmail || gotBody.VerifyURL != msg.VerifyURL {
		t.Fatalf("gotBody = %+v, want To=%q VerifyURL=%q", gotBody, msg.ToEmail, msg.VerifyURL)
	}

	// Non-2xx must return an error that does not leak API key or VerifyURL.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer failSrv.Close()

	failSender := NewHTTPSender(failSrv.URL, "secret-api-key", "noreply@galaxify.local", failSrv.Client())
	err := failSender.SendVerification(context.Background(), msg)
	if err == nil {
		t.Fatal("expected error on 502 response")
	}
	if strings.Contains(err.Error(), "secret-api-key") || strings.Contains(err.Error(), "secret-raw-token") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestNewSenderFromConfig(t *testing.T) {
	if _, err := NewSenderFromConfig(Config{Provider: "sink", SinkDir: t.TempDir()}); err != nil {
		t.Fatalf("sink config failed: %v", err)
	}
	if _, err := NewSenderFromConfig(Config{Provider: "smtp", SMTPAddr: "localhost:1025"}); err != nil {
		t.Fatalf("smtp config failed: %v", err)
	}
	if _, err := NewSenderFromConfig(Config{Provider: "http", APIURL: "https://mail.example/send"}); err != nil {
		t.Fatalf("http config failed: %v", err)
	}
	if _, err := NewSenderFromConfig(Config{Provider: "http"}); err == nil {
		t.Fatal("expected error for http without APIURL")
	}
	if _, err := NewSenderFromConfig(Config{Provider: "unknown"}); err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

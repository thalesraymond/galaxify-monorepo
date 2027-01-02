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

func sampleNotice() EmailChangedNotice {
	return EmailChangedNotice{
		ToEmail:   "old@example.com",
		Username:  "spacecadet",
		ChangedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
	}
}

func TestSendEmailChangedNotice(t *testing.T) {
	notice := sampleNotice()

	t.Run("MemorySink", func(t *testing.T) {
		sink := NewMemorySink()
		if err := sink.SendEmailChangedNotice(context.Background(), notice); err != nil {
			t.Fatalf("SendEmailChangedNotice: %v", err)
		}
		got := sink.Notices()
		if len(got) != 1 || got[0].ToEmail != notice.ToEmail || got[0].Username != notice.Username {
			t.Fatalf("notices = %+v, want [%+v]", got, notice)
		}

		wantErr := errors.New("notice outage")
		sink.SetNoticeError(wantErr)
		if err := sink.SendEmailChangedNotice(context.Background(), notice); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		// SendVerification remains unaffected by SetNoticeError.
		if err := sink.SendVerification(context.Background(), sampleEmail()); err != nil {
			t.Fatalf("SendVerification affected by noticeErr: %v", err)
		}

		sink.Reset()
		if len(sink.Notices()) != 0 {
			t.Fatal("expected empty notices after reset")
		}
	})

	t.Run("LocalSink", func(t *testing.T) {
		dir := t.TempDir()
		sink := NewLocalSink(dir)
		if err := sink.SendEmailChangedNotice(context.Background(), notice); err != nil {
			t.Fatalf("SendEmailChangedNotice: %v", err)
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
		var decoded EmailChangedNotice
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if decoded.ToEmail != notice.ToEmail || decoded.Username != notice.Username || !decoded.ChangedAt.Equal(notice.ChangedAt) {
			t.Fatalf("decoded = %+v, want %+v", decoded, notice)
		}
	})

	t.Run("SMTPSender", func(t *testing.T) {
		var capturedTo []string
		var capturedMsg string
		sender := NewSMTPSender("localhost:1025", "noreply@galaxify.local", "", "")
		sender.sendMail = func(addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
			capturedTo = to
			capturedMsg = string(msg)
			return nil
		}
		if err := sender.SendEmailChangedNotice(context.Background(), notice); err != nil {
			t.Fatalf("SendEmailChangedNotice: %v", err)
		}
		if len(capturedTo) != 1 || capturedTo[0] != notice.ToEmail {
			t.Fatalf("capturedTo = %v, want [%s]", capturedTo, notice.ToEmail)
		}
		if !strings.Contains(capturedMsg, "Subject: Your Galaxify email address was changed") {
			t.Fatalf("unexpected SMTP subject/body: %s", capturedMsg)
		}
	})

	t.Run("HTTPSender", func(t *testing.T) {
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
		if err := sender.SendEmailChangedNotice(context.Background(), notice); err != nil {
			t.Fatalf("SendEmailChangedNotice: %v", err)
		}
		if gotAuth != "Bearer secret-api-key" {
			t.Fatalf("Authorization = %q, want Bearer secret-api-key", gotAuth)
		}
		if gotBody.To != notice.ToEmail || gotBody.ChangedAt != notice.ChangedAt.Format(time.RFC3339) {
			t.Fatalf("gotBody = %+v", gotBody)
		}

		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer failSrv.Close()

		failSender := NewHTTPSender(failSrv.URL, "secret-api-key", "noreply@galaxify.local", failSrv.Client())
		err := failSender.SendEmailChangedNotice(context.Background(), notice)
		if err == nil {
			t.Fatal("expected error on 502 response")
		}
		if strings.Contains(err.Error(), "secret-api-key") {
			t.Fatalf("error leaked secret: %v", err)
		}
	})
}

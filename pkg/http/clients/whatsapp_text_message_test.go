package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coneno/logger"
)

// captureClientLogs runs fn with the client's loggers writing to a buffer, and returns it.
func captureClientLogs(t *testing.T, fn func()) string {
	t.Helper()
	var logs bytes.Buffer
	loggers := []*log.Logger{logger.Debug, logger.Info, logger.Warning, logger.Error}
	previous := make([]io.Writer, len(loggers))
	for i, l := range loggers {
		previous[i] = l.Writer()
		l.SetOutput(&logs)
	}
	defer func() {
		for i, l := range loggers {
			l.SetOutput(previous[i])
		}
	}()
	fn()
	return logs.String()
}

// A free-form text message goes to Meta as a "text" message to the recipient, without link
// preview, and its id is returned like a template message's; the text itself is not logged.
// Fails if the payload is not Meta's text message shape, if the id is lost, or if the text or the
// full number reaches the logs.
func TestSendTextMessage(t *testing.T) {
	var got map[string]any
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"messaging_product":"whatsapp","messages":[{"id":"wamid.TEXT1"}]}`))
	}))
	t.Cleanup(server.Close)
	c := NewWhatsAppClient("test-token", "test-phone-id", "")
	c.apiBaseURL = server.URL

	const text = "Grazie! 3,1% dei partecipanti"
	var wamid string
	var err error
	logged := captureClientLogs(t, func() {
		wamid, err = c.SendTextMessage(context.Background(), "+393331234567", text)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wamid != "wamid.TEXT1" {
		t.Errorf("wamid %q, want wamid.TEXT1", wamid)
	}
	if path != "/test-phone-id/messages" {
		t.Errorf("posted to %q", path)
	}
	want := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                "+393331234567",
		"type":              "text",
		"text":              map[string]any{"preview_url": false, "body": text},
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("payload %s, want %s", gotJSON, wantJSON)
	}
	for _, leaked := range []string{text, "393331234567"} {
		if strings.Contains(logged, leaked) {
			t.Errorf("the logs hold %q: %q", leaked, logged)
		}
	}
	if !strings.Contains(logged, "WhatsApp SendTextMessage") {
		t.Errorf("the send is not logged: %q", logged)
	}
}

// A refusal of a text message is a WhatsAppSendError like a template message's, so the scheduler
// applies the same retry policy to it.
// Fails if the error loses Meta's code.
func TestSendTextMessageRefused(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":131047,"message":"Re-engagement message"}}`))
	}))
	t.Cleanup(server.Close)
	c := NewWhatsAppClient("test-token", "test-phone-id", "")
	c.apiBaseURL = server.URL

	var err error
	captureClientLogs(t, func() {
		_, err = c.SendTextMessage(context.Background(), "+393331234567", "x")
	})
	sendErr, ok := err.(*WhatsAppSendError)
	if !ok || sendErr.Code != 131047 || sendErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("error %v, want a WhatsAppSendError with code 131047", err)
	}
}

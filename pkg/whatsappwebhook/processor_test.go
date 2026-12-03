package whatsappwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/coneno/logger"
)

const (
	testInstance      = "italy"
	testPhoneNumberID = "1234567890"
	senderDigits      = "393331234567"
	senderE164        = "+393331234567"
)

// recorder is a Handler that records the events it gets, as text. errs are returned by the first
// calls, one each.
type recorder struct {
	mu     sync.Mutex
	events []string
	errs   []error
}

func (r *recorder) record(event string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	if len(r.errs) > 0 {
		err := r.errs[0]
		r.errs = r.errs[1:]
		return err
	}
	return nil
}

func (r *recorder) StatusReported(_ context.Context, instanceID string, s StatusUpdate) error {
	return r.record(fmt.Sprintf("status %s %s %s %d %v", instanceID, s.WAMID, s.Status, s.At, s.ErrorCodes))
}

func (r *recorder) StopReceived(_ context.Context, instanceID, phone string) error {
	return r.record(fmt.Sprintf("stop %s %s", instanceID, phone))
}

func (r *recorder) ButtonTapped(_ context.Context, instanceID string, tap ButtonTap) error {
	return r.record(fmt.Sprintf("tap %s %s %q %q", instanceID, tap.Phone, tap.Payload, tap.RepliedTo))
}

func (r *recorder) taken() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := r.events
	r.events = nil
	return events
}

type obj = map[string]any

func body(t *testing.T, phoneNumberID string, statuses, messages []obj) []byte {
	t.Helper()
	value := obj{"messaging_product": "whatsapp", "metadata": obj{"phone_number_id": phoneNumberID}}
	if statuses != nil {
		value["statuses"] = statuses
	}
	if messages != nil {
		value["messages"] = messages
		value["contacts"] = []obj{{"profile": obj{"name": "Mario Rossi"}, "wa_id": senderDigits}}
	}
	b, err := json.Marshal(obj{"object": "whatsapp_business_account", "entry": []obj{{"changes": []obj{{"field": "messages", "value": value}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func text(from, b string) obj {
	return obj{"from": from, "type": "text", "text": obj{"body": b}}
}

func newRecordingProcessor() (*Processor, *recorder) {
	r := &recorder{}
	return NewProcessor(r, SingleInstance(testPhoneNumberID, testInstance)), r
}

func captureLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	loggers := []*log.Logger{logger.Debug, logger.Info, logger.Warning, logger.Error}
	for _, l := range loggers {
		prev := l.Writer()
		l.SetOutput(&buf)
		defer l.SetOutput(prev)
	}
	fn()
	return buf.String()
}

func requireEvents(t *testing.T, r *recorder, want ...string) {
	t.Helper()
	got := r.taken()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Every status of a payload reaches the handler with its id, status, time and error codes in
// Meta's order.
// Fails if a status is dropped or its fields are misread.
func TestStatusesReachTheHandler(t *testing.T) {
	p, r := newRecordingProcessor()
	captureLogs(t, func() {
		if err := p.Process(context.Background(), body(t, testPhoneNumberID, []obj{
			{"id": "wamid.A", "status": "read", "timestamp": "1731900000"},
			{"id": "wamid.B", "status": "failed", "timestamp": "x", "errors": []obj{{"code": 131000}, {"code": 131026}}},
		}, nil)); err != nil {
			t.Fatal(err)
		}
	})
	requireEvents(t, r,
		"status italy wamid.A read 1731900000 []",
		"status italy wamid.B failed 0 [131000 131026]")
}

// A reply STOP, in any case and with spaces around it, reaches the handler with the sender in
// international form; any other text, and any sender that is not a number, does not.
// Fails if a STOP is missed, or anything else is taken for one.
func TestStopReachesTheHandler(t *testing.T) {
	p, r := newRecordingProcessor()
	captureLogs(t, func() {
		for _, b := range []string{"STOP", "stop", "  Stop ", "\tsToP\n"} {
			_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{text(senderDigits, b)}))
		}
		_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{text(senderE164, "STOP")}))
	})
	stop := "stop italy " + senderE164
	requireEvents(t, r, stop, stop, stop, stop, stop)

	captureLogs(t, func() {
		for _, b := range []string{"", "STOP.", "STOP please", "basta", "S T O P"} {
			_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{text(senderDigits, b)}))
		}
		for _, from := range []string{"", "+", "39 333 1234567", "39333abc4567", "1234567890123456"} {
			_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{text(from, "STOP")}))
		}
		_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{{"from": senderDigits, "type": "image", "text": obj{"body": "STOP"}}}))
	})
	requireEvents(t, r)
}

// A tap on a quick-reply button reaches the handler with the sender, the button's payload and
// the message it answers; other message types do not.
// Fails if a tap is dropped or misread, or another type is taken for a tap.
func TestButtonTapsReachTheHandler(t *testing.T) {
	p, r := newRecordingProcessor()
	captureLogs(t, func() {
		_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{
			{"from": senderDigits, "type": "button", "button": obj{"payload": "weekly-no-symptoms:influweb", "text": "Nessun sintomo"}, "context": obj{"id": "wamid.R"}},
			{"from": senderDigits, "type": "button", "button": obj{"payload": "p", "text": "x"}},
			{"from": senderDigits, "type": "button"},
			{"from": senderDigits, "type": "interactive", "interactive": obj{"type": "button_reply", "button_reply": obj{"id": "STOP"}}},
		}))
	})
	requireEvents(t, r,
		`tap italy +393331234567 "weekly-no-symptoms:influweb" "wamid.R"`,
		`tap italy +393331234567 "p" ""`)
}

// Payloads that are not for this platform reach nothing; an unreadable one is reported as such.
// Fails if any of them reaches the handler, or a malformed payload is not ErrMalformedPayload.
func TestPayloadsNotForThisProcessing(t *testing.T) {
	p, r := newRecordingProcessor()
	captureLogs(t, func() {
		if err := p.Process(context.Background(), []byte("{not json")); !errors.Is(err, ErrMalformedPayload) {
			t.Errorf("malformed payload: %v, want ErrMalformedPayload", err)
		}
		other, _ := json.Marshal(obj{"object": "page", "entry": []obj{}})
		_ = p.Process(context.Background(), other)
		_ = p.Process(context.Background(), body(t, "999", []obj{{"id": "wamid.X", "status": "read"}}, []obj{text(senderDigits, "STOP")}))
		wrongField, _ := json.Marshal(obj{"object": "whatsapp_business_account", "entry": []obj{{"changes": []obj{{"field": "account_update",
			"value": obj{"metadata": obj{"phone_number_id": testPhoneNumberID}, "messages": []obj{text(senderDigits, "STOP")}}}}}}})
		_ = p.Process(context.Background(), wrongField)
	})
	requireEvents(t, r)
}

// A handler error is returned, so that Meta delivers the payload again, after the rest of the
// payload was handled.
// Fails if the error is lost, or stops the rest of the payload.
func TestHandlerErrorsAreReturned(t *testing.T) {
	p, r := newRecordingProcessor()
	failure := errors.New("database down")
	r.errs = []error{failure}
	var err error
	captureLogs(t, func() {
		err = p.Process(context.Background(), body(t, testPhoneNumberID,
			[]obj{{"id": "wamid.A", "status": "read", "timestamp": "1"}},
			[]obj{text(senderDigits, "STOP")}))
	})
	if !errors.Is(err, failure) {
		t.Errorf("error %v, want the handler's", err)
	}
	requireEvents(t, r, "status italy wamid.A read 1 []", "stop italy "+senderE164)
}

// What participants write, the button label and the sender's profile name never reach the logs;
// the number appears masked only.
// Fails if any of them is logged.
func TestNothingOfTheMessageIsLogged(t *testing.T) {
	p, _ := newRecordingProcessor()
	logged := captureLogs(t, func() {
		_ = p.Process(context.Background(), body(t, testPhoneNumberID, nil, []obj{
			text(senderDigits, "ho la febbre a 39"),
			{"from": senderDigits, "type": "button", "button": obj{"payload": "p", "text": "Nessun sintomo"}},
			{"from": senderDigits, "type": "image"},
		}))
	})
	for _, leaked := range []string{"febbre", "Nessun sintomo", "Mario Rossi", senderDigits} {
		if strings.Contains(logged, leaked) {
			t.Errorf("the logs carry %q: %q", leaked, logged)
		}
	}
}

func TestSingleInstance(t *testing.T) {
	resolve := SingleInstance("123", "italy")
	if got, ok := resolve("123"); !ok || got != "italy" {
		t.Errorf("123: %q %v, want italy", got, ok)
	}
	for _, id := range []string{"", "1234", "12"} {
		if _, ok := resolve(id); ok {
			t.Errorf("%q resolved", id)
		}
	}
	if _, ok := SingleInstance("", "italy")(""); ok {
		t.Error("an unconfigured number id resolves an empty one")
	}
}

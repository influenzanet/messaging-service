// Package whatsappwebhook reads the notifications Meta sends to the WhatsApp webhook and turns
// them into events for a Handler: the delivery statuses of the messages the platform sent, a
// reply "STOP", and taps on the quick-reply buttons of template messages. It is an adapter: it
// knows Meta's payload, and nothing of what the messaging service does with the events, its
// database or the other services. The Handler is the messaging service's (see
// pkg/whatsappinbound).
//
// The package does not receive anything itself. The endpoint that Meta calls checks the
// signature of the request and hands its body to Processor.Process; that endpoint may run in
// another service or outside the cluster.
package whatsappwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/coneno/logger"
	"github.com/influenzanet/messaging-service/pkg/types"
)

// StopKeyword is the only reply that opts a participant out. Case and surrounding spaces are
// ignored; any other text changes nothing.
const StopKeyword = "STOP"

// ErrMalformedPayload reports a body that is not a webhook payload. Delivering it again cannot
// change that, so it is not to be retried.
var ErrMalformedPayload = errors.New("not a WhatsApp webhook payload")

// StatusUpdate is a delivery status Meta reported for a message the platform sent.
type StatusUpdate struct {
	// WAMID is the id Meta gave the message. It holds the recipient's number: log it only as
	// types.WAMIDLogRef.
	WAMID  string
	Status string
	// At is the moment of the status as Meta reported it, in Unix seconds (0 when unreadable).
	At int64
	// ErrorCodes are Meta's error codes on a failed status, in Meta's order.
	ErrorCodes []int
}

// ButtonTap is a tap on a quick-reply button of a template message.
type ButtonTap struct {
	// Phone is the participant's number, in international form ("+" and digits).
	Phone string
	// Payload is the button's payload, set by the platform when the message was sent.
	Payload string
	// RepliedTo is the wamid of the message whose button was tapped, "" when Meta named none.
	RepliedTo string
}

// Handler acts on the events of the webhook. A method returns an error only for a failure that
// may pass (a database or a service unreachable): Process then reports it, after handling the
// rest of the payload, so that Meta delivers the notification again. A handler must therefore
// accept the same event more than once.
type Handler interface {
	StatusReported(ctx context.Context, instanceID string, s StatusUpdate) error
	// StopReceived: the participant with this number (international form) replied STOP.
	StopReceived(ctx context.Context, instanceID, phone string) error
	ButtonTapped(ctx context.Context, instanceID string, tap ButtonTap) error
}

// InstanceResolver names the instance a business phone number id belongs to; ok is false for a
// number that is not one of this platform's.
type InstanceResolver func(phoneNumberID string) (instanceID string, ok bool)

// SingleInstance resolves exactly one phone number id to one instance. An empty id resolves
// nothing.
func SingleInstance(phoneNumberID, instanceID string) InstanceResolver {
	return func(id string) (string, bool) {
		if phoneNumberID == "" || id != phoneNumberID {
			return "", false
		}
		return instanceID, true
	}
}

// Processor reads webhook payloads and hands their events to a Handler.
type Processor struct {
	handler   Handler
	instances InstanceResolver
}

// NewProcessor returns a Processor that hands the events of the business numbers instances
// knows to handler.
func NewProcessor(handler Handler, instances InstanceResolver) *Processor {
	return &Processor{handler: handler, instances: instances}
}

// Process handles one webhook payload, every status and message in it.
//
// Meta repeats a notification it is not sure was received, and the same payload may come more
// than once. Process returns the error of a handler call that failed for a reason that may pass,
// after handling the rest, and the endpoint then answers Meta with an error so that Meta sends
// the payload again. A payload that cannot be read gives ErrMalformedPayload, which is not to be
// retried. Anything else that cannot be acted on (an unknown business number, a message type
// this processing does not use) is logged and skipped.
//
// The text of a message is compared with the stop keyword and then dropped: it is never stored,
// logged or handed on, as it may hold health data; the label of a tapped button is not read.
// Phone numbers are logged masked only.
func (p *Processor) Process(ctx context.Context, body []byte) error {
	var payload envelope
	if err := json.Unmarshal(body, &payload); err != nil {
		logger.Warning.Printf("WhatsApp webhook: payload of %d bytes is not readable, dropped", len(body))
		return ErrMalformedPayload
	}
	if payload.Object != whatsAppBusinessAccount {
		logger.Warning.Printf("WhatsApp webhook: notification for object %q ignored", payload.Object)
		return nil
	}

	var retry error
	for _, e := range payload.Entry {
		for _, c := range e.Changes {
			if c.Field != messagesField {
				logger.Debug.Printf("WhatsApp webhook: field %q ignored", c.Field)
				continue
			}
			instanceID, ok := p.instances(c.Value.Metadata.PhoneNumberID)
			if !ok {
				logger.Warning.Printf("WhatsApp webhook: business number id %q is not this platform's, %d statuses and %d messages ignored",
					c.Value.Metadata.PhoneNumberID, len(c.Value.Statuses), len(c.Value.Messages))
				continue
			}
			for _, s := range c.Value.Statuses {
				if err := p.handler.StatusReported(ctx, instanceID, statusUpdateOf(s)); err != nil {
					retry = err
				}
			}
			for _, m := range c.Value.Messages {
				if err := p.handleMessage(ctx, instanceID, m); err != nil {
					retry = err
				}
			}
		}
	}
	return retry
}

func statusUpdateOf(s statusUpdate) StatusUpdate {
	at, _ := strconv.ParseInt(s.Timestamp, 10, 64)
	codes := make([]int, 0, len(s.Errors))
	for _, e := range s.Errors {
		codes = append(codes, e.Code)
	}
	return StatusUpdate{WAMID: s.ID, Status: s.Status, At: at, ErrorCodes: codes}
}

func (p *Processor) handleMessage(ctx context.Context, instanceID string, m inboundMessage) error {
	phone, ok := senderNumber(m.From)
	if !ok {
		logger.Warning.Printf("WhatsApp message: instance=%s type=%q without a usable sender number, ignored", instanceID, m.Type)
		return nil
	}
	switch {
	case isStop(m):
		return p.handler.StopReceived(ctx, instanceID, phone)
	case m.Type == "button" && m.Button != nil:
		tap := ButtonTap{Phone: phone, Payload: m.Button.Payload}
		if m.Context != nil {
			tap.RepliedTo = m.Context.ID
		}
		return p.handler.ButtonTapped(ctx, instanceID, tap)
	}
	logger.Info.Printf("WhatsApp message: instance=%s phone=%s type=%q outcome=ignored", instanceID, types.MaskPhone(phone), m.Type)
	return nil
}

// isStop tells whether the message is the stop keyword: a text message whose body, without the
// spaces around it, is STOP in any case.
func isStop(m inboundMessage) bool {
	return m.Type == "text" && m.Text != nil && strings.EqualFold(strings.TrimSpace(m.Text.Body), StopKeyword)
}

// senderNumber turns the sender as Meta writes it (digits, without "+") into the international
// form user-management expects. ok is false when it is not a number: empty, too long for E.164,
// or holding anything but digits after an optional "+".
func senderNumber(from string) (string, bool) {
	digits := strings.TrimPrefix(from, "+")
	if digits == "" || len(digits) > 15 {
		return "", false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return "+" + digits, true
}

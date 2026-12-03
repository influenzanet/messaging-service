package main

import (
	"context"
	"sync"
	"testing"

	"github.com/influenzanet/messaging-service/pkg/types"
	"go.mongodb.org/mongo-driver/bson"
)

// textAndTemplateSender records the template and text messages it is asked to send.
type textAndTemplateSender struct {
	mu        sync.Mutex
	templates []string
	texts     []string
	textTo    []string
}

func (s *textAndTemplateSender) SendTemplateMessage(_ context.Context, _ string, name string, _ string, _ map[string]string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.templates = append(s.templates, name)
	return "wamid.template", nil
}

func (s *textAndTemplateSender) SendTextMessage(_ context.Context, to, text string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, text)
	s.textTo = append(s.textTo, to)
	return "wamid.text", nil
}

// A queued message with a text is sent as a free-form text message, and one without as a
// template message; the text message is archived as delivered, without its text.
// Fails if a text message goes out as a template (or the other way round), or if its text is
// archived.
func TestWhatsAppTextMessagesAreSentAsText(t *testing.T) {
	db := newSchedulerTestDB(t)
	db.add(t, 1, 0)
	if _, err := db.service.AddToOutgoingWhatsApp(schedulerTestInstanceID, types.OutgoingWhatsApp{
		MessageType:   "quick-reply-feedback",
		ToPhoneNumber: "+393331234567",
		Lang:          "it",
		UserID:        "user-t",
		Text:          "Grazie! (Dati di prova)",
	}); err != nil {
		t.Fatal(err)
	}
	sender := &textAndTemplateSender{}

	runWhatsAppHandler(db.service, sender, 60)

	if len(sender.templates) != 1 || sender.templates[0] != "test_template" {
		t.Errorf("template sends %v, want the one template message", sender.templates)
	}
	if len(sender.texts) != 1 || sender.texts[0] != "Grazie! (Dati di prova)" || sender.textTo[0] != "+393331234567" {
		t.Errorf("text sends %v to %v, want the one text message to its recipient", sender.texts, sender.textTo)
	}
	if outgoing, sent := db.counts(t); outgoing != 0 || sent != 2 {
		t.Fatalf("queue %d, archive %d, want both messages archived", outgoing, sent)
	}
	var row bson.M
	ctx := context.Background()
	if err := db.sent.FindOne(ctx, bson.M{"messageType": "quick-reply-feedback"}).Decode(&row); err != nil {
		t.Fatal(err)
	}
	if _, has := row["text"]; has {
		t.Errorf("the archived text message keeps its text: %v", row)
	}
	if row["status"] != types.WhatsAppStatusDelivered || row["userId"] != "user-t" {
		t.Errorf("archived row %v, want delivered for user-t", row)
	}
}

// A sender that cannot send text messages does not send a queued text message as a template:
// the message is charged a failed attempt and stays queued for the bounded retry.
// Fails if the text message is sent through the template call, or archived as delivered.
func TestWhatsAppTextMessageWithATemplateOnlySender(t *testing.T) {
	db := newSchedulerTestDB(t)
	if _, err := db.service.AddToOutgoingWhatsApp(schedulerTestInstanceID, types.OutgoingWhatsApp{
		MessageType: "quick-reply-feedback", ToPhoneNumber: "+393331234567", Lang: "it", Text: "x",
	}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeWhatsAppSender{wamid: "wamid.x"}

	runWhatsAppHandler(db.service, sender, 60)

	if n := sender.callCount(); n != 0 {
		t.Errorf("%d template sends for a text message, want none", n)
	}
	if outgoing, sent := db.counts(t); outgoing != 1 || sent != 0 {
		t.Fatalf("queue %d, archive %d, want the message still queued", outgoing, sent)
	}
	if msg := db.oneOutgoing(t); msg.SendAttempt != 1 {
		t.Errorf("sendAttempt %d, want 1", msg.SendAttempt)
	}
}

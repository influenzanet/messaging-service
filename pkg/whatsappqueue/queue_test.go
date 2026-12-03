package whatsappqueue

import (
	"errors"
	"testing"

	"github.com/influenzanet/messaging-service/pkg/types"
	umAPI "github.com/influenzanet/user-management-service/pkg/api"
)

type store struct{ added []types.OutgoingWhatsApp }

func (s *store) AddToOutgoingWhatsApp(_ string, msg types.OutgoingWhatsApp) (types.OutgoingWhatsApp, error) {
	s.added = append(s.added, msg)
	return msg, nil
}

// Only a message the scheduler can send is queued: a number, and either a template or a text.
// Fails if a message without a number, with both or with neither is queued, or a good one is not.
func TestQueue(t *testing.T) {
	s := &store{}
	good := []types.OutgoingWhatsApp{
		TemplateMessage("weekly", "u", "+39333", "weekly_reminder_v3", "it", map[string]string{"button_0": "t"}),
		TextMessage("quick-response-reply", "u", "+39333", "it", "Grazie", 0),
	}
	for _, msg := range good {
		if _, err := Queue(s, "i", msg); err != nil {
			t.Errorf("%+v: %v", msg, err)
		}
	}
	bad := []types.OutgoingWhatsApp{
		TextMessage("r", "u", "", "it", "Grazie", 0),
		TemplateMessage("w", "u", "", "tpl", "it", nil),
		{MessageType: "x", ToPhoneNumber: "+39333"},
		{MessageType: "x", ToPhoneNumber: "+39333", TemplateName: "tpl", Text: "and text"},
	}
	for _, msg := range bad {
		if _, err := Queue(s, "i", msg); !errors.Is(err, ErrNotSendable) {
			t.Errorf("%+v: %v, want ErrNotSendable", msg, err)
		}
	}
	if len(s.added) != len(good) {
		t.Errorf("%d queued, want %d", len(s.added), len(good))
	}
	if s.added[1].Text != "Grazie" || s.added[1].TemplateName != "" || s.added[0].TemplateName != "weekly_reminder_v3" || s.added[0].Text != "" {
		t.Errorf("queued %+v", s.added)
	}
}

// The number is the first confirmed phone contact.
// Fails if an unconfirmed phone or an e-mail is used.
func TestVerifiedPhone(t *testing.T) {
	user := &umAPI.User{ContactInfos: []*umAPI.ContactInfo{
		{Type: "email", ConfirmedAt: 1, Address: &umAPI.ContactInfo_Email{Email: "a@b.c"}},
		{Type: "phone", ConfirmedAt: 0, Address: &umAPI.ContactInfo_Phone{Phone: "+391"}},
		{Type: "phone", ConfirmedAt: 5, Address: &umAPI.ContactInfo_Phone{Phone: "+392"}},
	}}
	if got := VerifiedPhone(user); got != "+392" {
		t.Errorf("got %q, want +392", got)
	}
	if got := VerifiedPhone(&umAPI.User{}); got != "" {
		t.Errorf("got %q for an account without phone", got)
	}
}

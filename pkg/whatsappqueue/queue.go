// Package whatsappqueue builds the WhatsApp messages the messaging service puts in the outgoing
// queue, and queues them. It is the one place that knows the shape of a queued message: the
// bulk sends (template messages) and the replies to participants (free-form text messages) both
// go through it, and the message-scheduler sends what it finds in the queue.
package whatsappqueue

import (
	"errors"

	"github.com/influenzanet/messaging-service/pkg/types"
	umAPI "github.com/influenzanet/user-management-service/pkg/api"
)

// Store is the write to the outgoing queue.
type Store interface {
	AddToOutgoingWhatsApp(instanceID string, msg types.OutgoingWhatsApp) (types.OutgoingWhatsApp, error)
}

// VerifiedPhone is the number WhatsApp messages go to: the account's first confirmed phone
// contact, or "" when it has none.
func VerifiedPhone(user *umAPI.User) string {
	for _, ci := range user.GetContactInfos() {
		if ci.GetType() == "phone" && ci.GetConfirmedAt() > 0 {
			return ci.GetPhone()
		}
	}
	return ""
}

// TemplateMessage is a template message to queue: one of Meta's approved templates, in lang,
// with its parameters.
func TemplateMessage(messageType, userID, phone, templateName, lang string, params map[string]string) types.OutgoingWhatsApp {
	return types.OutgoingWhatsApp{
		MessageType:   messageType,
		ToPhoneNumber: phone,
		TemplateName:  templateName,
		Lang:          lang,
		ContentParams: params,
		UserID:        userID,
	}
}

// TextMessage is a free-form text message to queue. Meta delivers it only inside the 24-hour
// window that a message from the participant opens, so it is only for answering one. at is when
// it was queued (0: now).
func TextMessage(messageType, userID, phone, lang, text string, at int64) types.OutgoingWhatsApp {
	return types.OutgoingWhatsApp{
		MessageType:   messageType,
		ToPhoneNumber: phone,
		Lang:          lang,
		Text:          text,
		UserID:        userID,
		AddedAt:       at,
	}
}

// ErrNotSendable reports a message the scheduler could not send: without a number, or that is
// neither one template message nor one text message.
var ErrNotSendable = errors.New("whatsapp message not sendable: it needs a number, and either a template or a text")

// Queue checks the message and puts it in the outgoing queue of the instance.
func Queue(store Store, instanceID string, msg types.OutgoingWhatsApp) (types.OutgoingWhatsApp, error) {
	if msg.ToPhoneNumber == "" || (msg.TemplateName == "") == (msg.Text == "") {
		return msg, ErrNotSendable
	}
	return store.AddToOutgoingWhatsApp(instanceID, msg)
}

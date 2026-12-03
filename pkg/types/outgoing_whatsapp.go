package types

import "go.mongodb.org/mongo-driver/bson/primitive"

type OutgoingWhatsApp struct {
	ID              primitive.ObjectID `bson:"_id,omitempty"`
	MessageType     string             `bson:"messageType"`
	ToPhoneNumber   string             `bson:"toPhoneNumber"`
	TemplateName    string             `bson:"templateName"`
	Lang            string             `bson:"lang"`
	ContentParams   map[string]string  `bson:"contentParams,omitempty"`
	UserID          string             `bson:"userId,omitempty"`
	AddedAt         int64              `bson:"addedAt"`
	LastSendAttempt int64              `bson:"lastSendAttempt"`
	SendAttempt     int                `bson:"sendAttempt"`
	// Delivered records that Meta accepted the message, before it is archived. A row that
	// carries it is waiting for its archive write to succeed and must never be sent again.
	Delivered bool `bson:"delivered,omitempty"`
	// WAMID is the id Meta gave the message when it accepted it, recorded with Delivered. It
	// holds the recipient's full number, like the queued row itself: the archive does not keep
	// it, only its hash (SentWhatsApp.WAMIDHash), on which the delivery statuses Meta reports
	// later are matched. It is absent on a message Meta never accepted, and on one whose
	// acceptance named no id.
	WAMID string `bson:"wamid,omitempty"`
	// Text, when set, makes this a free-form text message instead of a template message:
	// TemplateName and ContentParams are then empty. Meta delivers such a message only inside
	// the 24-hour window that a message from the participant opens, so it is queued only as an
	// answer to one (the reply to a quick-reply tap). Like ContentParams, it is not archived.
	Text string `bson:"text,omitempty"`
}

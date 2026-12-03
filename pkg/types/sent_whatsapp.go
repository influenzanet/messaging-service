package types

import "time"

// Outcomes of a WhatsApp message that left the outgoing queue. Without them an archived row
// that Meta accepted and one the scheduler gave up on cannot be told apart: both carry the
// same fields, sendAttempt included.
const (
	WhatsAppStatusDelivered = "delivered"
	WhatsAppStatusFailed    = "failed"
	// WhatsAppStatusCancelled marks a message taken out of the queue unsent because the
	// participant withdrew WhatsApp or the subscription it belonged to.
	WhatsAppStatusCancelled = "cancelled"
	// WhatsAppStatusExpired marks a message taken out of the queue unsent because it waited
	// longer than the scheduler's maximum age.
	WhatsAppStatusExpired = "expired"
)

// WhatsAppSendOutcome is how a message left the queue. On a failure it names Meta's numeric
// error code and the class the retry policy read from it; Meta's free-form message and
// response body are deliberately not kept, as either may carry personal data.
type WhatsAppSendOutcome struct {
	Status     string
	ErrorCode  int
	ErrorClass string
}

// SentWhatsApp is an archived message: the queued message as it was last read, plus the
// outcome that took it out of the queue. The outcome fields belong to the archive alone, so
// they are kept off OutgoingWhatsApp and never written to the queue.
type SentWhatsApp struct {
	OutgoingWhatsApp `bson:",inline"`

	Status string `bson:"status"`
	// ErrorCode is 0 on a delivered message and on a failure that never reached Meta.
	ErrorCode int `bson:"errorCode"`
	// ErrorClass is empty on a delivered message.
	ErrorClass string `bson:"errorClass,omitempty"`
	// SentAt is the moment the message was archived, delivered or given up on.
	SentAt int64 `bson:"sentAt"`
	// ArchivedAt is the same moment as a BSON date, to millisecond precision: the archive's
	// retention index expires rows on it, and such an index ignores a number like SentAt.
	ArchivedAt time.Time `bson:"archivedAt"`
	// WAMIDHash is WAMIDHash of the id Meta gave the message, the key its delivery statuses
	// are matched on. The id itself is not archived (the embedded WAMID stays empty): it holds
	// the recipient's full number. Absent on a message Meta did not accept or named no id for.
	WAMIDHash string `bson:"wamidHash,omitempty"`

	// The delivery status Meta reported for the message through the webhook, after it accepted
	// it. These fields are kept apart from Status, which says how the message left the queue
	// (there "delivered" only means that Meta accepted it). They are absent until a status
	// arrives; see WhatsAppDeliveryStatusRank for the order in which they may change.
	MetaStatus string `bson:"metaStatus,omitempty"`
	// MetaStatusAt is the moment of that status as Meta reported it, in Unix seconds.
	MetaStatusAt int64 `bson:"metaStatusAt,omitempty"`
	// MetaErrorCode is Meta's numeric error code of a failed status. Meta's error title, message
	// and details are not kept.
	MetaErrorCode int `bson:"metaErrorCode,omitempty"`

	// QuickReplyAt is the moment (Unix seconds) the webhook took in a tap on one of the message's
	// quick-reply buttons. A message accepts one tap: the field is set by a conditional update, so
	// of two taps, or of Meta delivering the same tap twice, only the first one acts. Absent until
	// then; removed again when acting on the tap failed for a reason that may pass, so that Meta's
	// retry can act on it.
	QuickReplyAt int64 `bson:"quickReplyAt,omitempty"`
}

// QuickReplyClaimResult is what taking in a quick-reply tap on an archived message did.
type QuickReplyClaimResult int

const (
	// QuickReplyClaimed: the tap is this call's to act on; the message now has QuickReplyAt.
	QuickReplyClaimed QuickReplyClaimResult = iota + 1
	// QuickReplyAlreadyTaken: an earlier tap on the same message was taken in (a second tap, or
	// Meta delivering the same one again).
	QuickReplyAlreadyTaken
	// QuickReplyUnknownMessage: no archived message has this id (not sent by the scheduler, or
	// purged with its account or by the retention index).
	QuickReplyUnknownMessage
	// QuickReplyTooOld: the message was sent before the oldest moment a tap is accepted for.
	QuickReplyTooOld
)

// String names the result in the logs.
func (r QuickReplyClaimResult) String() string {
	switch r {
	case QuickReplyClaimed:
		return "claimed"
	case QuickReplyAlreadyTaken:
		return "already_taken"
	case QuickReplyUnknownMessage:
		return "unknown_message"
	case QuickReplyTooOld:
		return "too_old"
	}
	return "unknown"
}

// Delivery statuses Meta reports for a message it accepted.
const (
	MetaStatusSent      = "sent"
	MetaStatusDelivered = "delivered"
	MetaStatusRead      = "read"
	MetaStatusFailed    = "failed"
)

// WhatsAppDeliveryStatusRank orders Meta's delivery statuses. Meta's notifications can arrive
// out of order (a read before its delivered), so a status replaces the recorded one only when it
// ranks higher. Failed ranks highest: it is final, and the error code it carries is never lost
// to a late sent or delivered. A status not listed here (0) is not recorded.
func WhatsAppDeliveryStatusRank(status string) int {
	switch status {
	case MetaStatusSent:
		return 1
	case MetaStatusDelivered:
		return 2
	case MetaStatusRead:
		return 3
	case MetaStatusFailed:
		return 4
	}
	return 0
}

// DeliveryStatusResult is what recording a delivery status did.
type DeliveryStatusResult int

const (
	// DeliveryStatusRecorded: the archived message now has this status.
	DeliveryStatusRecorded DeliveryStatusResult = iota + 1
	// DeliveryStatusUnchanged: the archived message already had this status or a later one.
	DeliveryStatusUnchanged
	// DeliveryStatusUnknownMessage: no archived message has this id. The message was not sent
	// by the message-scheduler (a verification code from user-management, or a message sent
	// outside the platform with the same business number), or its row is gone (purged with its
	// account or by the retention index). Meta reports the statuses of every message sent from
	// the number, so this is expected.
	DeliveryStatusUnknownMessage
	// DeliveryStatusNotTracked: a status WhatsAppDeliveryStatusRank does not rank; nothing is
	// looked up or written.
	DeliveryStatusNotTracked
)

// Known reports whether the status is about a message the archive holds, whether or not
// recording it changed the row.
func (r DeliveryStatusResult) Known() bool {
	return r == DeliveryStatusRecorded || r == DeliveryStatusUnchanged
}

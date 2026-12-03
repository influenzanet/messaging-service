// Package whatsappinbound is what the messaging service does with what participants and Meta send
// to the WhatsApp webhook. It implements whatsappwebhook.Handler: the webhook package reads Meta's
// payload, this package acts on it with the messaging service's own data (the archive of sent
// messages, the outgoing queue, the message templates) and its calls to the other services.
//
//   - A delivery status is recorded on the archived message; a message Meta could not deliver
//     because the number is not on WhatsApp (error 131026) takes WhatsApp out of the
//     participant's notification channels, through user-management.
//   - A reply "STOP" does the same.
//   - A tap on a quick-response button is passed to study-service, and answered with one reply
//     (see quick_response.go).
package whatsappinbound

import (
	"context"
	"time"

	"github.com/coneno/logger"
	"github.com/influenzanet/messaging-service/pkg/types"
	"github.com/influenzanet/messaging-service/pkg/whatsappwebhook"
	umAPI "github.com/influenzanet/user-management-service/pkg/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// UndeliverableErrorCode is Meta's error for a message to a number that is not on WhatsApp or
// cannot receive it. It removes the channel on its first occurrence.
const UndeliverableErrorCode = 131026

// DefaultCallTimeout bounds each call to user-management and study-service.
const DefaultCallTimeout = 5 * time.Second

// DeliveryStatusStore records Meta's delivery statuses on the archived messages.
type DeliveryStatusStore interface {
	RecordWhatsAppDeliveryStatus(instanceID, wamid, status string, at int64, errorCode int) (userID string, result types.DeliveryStatusResult, err error)
}

// ChannelRemover is the user-management call that takes WhatsApp out of a participant's channels.
type ChannelRemover interface {
	RemoveWhatsAppChannel(ctx context.Context, in *umAPI.RemoveWhatsAppChannelReq, opts ...grpc.CallOption) (*umAPI.RemoveWhatsAppChannelResp, error)
}

// Handler acts on the webhook's events for the messaging service.
type Handler struct {
	archive  DeliveryStatusStore
	channels ChannelRemover
	// quick handles the taps on quick-response buttons; nil when they are not turned on.
	quick *quickResponses
	// CallTimeout bounds each call to user-management and study-service.
	CallTimeout time.Duration
}

var _ whatsappwebhook.Handler = (*Handler)(nil)

// New returns a Handler that records statuses in archive and removes channels through channels.
// Taps on quick-response buttons are logged and ignored until WithQuickResponses turns them on.
func New(archive DeliveryStatusStore, channels ChannelRemover) *Handler {
	return &Handler{archive: archive, channels: channels, CallTimeout: DefaultCallTimeout}
}

// StatusReported records a delivery status, and removes the WhatsApp channel of a participant
// whose number Meta cannot deliver to.
func (h *Handler) StatusReported(ctx context.Context, instanceID string, s whatsappwebhook.StatusUpdate) error {
	errorCode := 0
	undeliverable := false
	for _, code := range s.ErrorCodes {
		if errorCode == 0 {
			errorCode = code
		}
		if code == UndeliverableErrorCode {
			undeliverable = true
		}
	}

	// The wamid holds the recipient's number: only its reference is logged.
	ref := types.WAMIDLogRef(s.WAMID)
	userID, result, err := h.archive.RecordWhatsAppDeliveryStatus(instanceID, s.WAMID, s.Status, s.At, errorCode)
	if err != nil {
		logger.Error.Printf("WhatsApp status: instance=%s wamid_ref=%s status=%q could not be recorded: %v", instanceID, ref, s.Status, err)
		return err
	}
	switch result {
	case types.DeliveryStatusRecorded:
		logger.Debug.Printf("WhatsApp status: instance=%s wamid_ref=%s status=%q recorded", instanceID, ref, s.Status)
	case types.DeliveryStatusUnchanged:
		logger.Debug.Printf("WhatsApp status: instance=%s wamid_ref=%s status=%q already recorded, or a later one", instanceID, ref, s.Status)
	case types.DeliveryStatusUnknownMessage:
		logger.Debug.Printf("WhatsApp status: instance=%s wamid_ref=%s status=%q for a message the message-scheduler did not send (a verification code, a message sent outside the platform, or one already purged): nothing to record, this is expected", instanceID, ref, s.Status)
	case types.DeliveryStatusNotTracked:
		logger.Debug.Printf("WhatsApp status: instance=%s wamid_ref=%s status=%q is not a delivery status this service tracks, ignored", instanceID, ref, s.Status)
	}
	if !result.Known() || s.Status != types.MetaStatusFailed {
		return nil
	}
	logger.Info.Printf("WhatsApp status: instance=%s wamid_ref=%s user=%s failed code=%d", instanceID, ref, userID, errorCode)
	if !undeliverable {
		return nil
	}
	if userID == "" {
		logger.Warning.Printf("WhatsApp status: instance=%s wamid_ref=%s undeliverable message without an account, no channel to remove", instanceID, ref)
		return nil
	}
	// Removing the channel is asked again for a status seen before, whether or not this call
	// recorded it: a retry after user-management was unreachable must still remove it, and
	// user-management changes nothing the second time.
	return h.removeChannel(ctx, instanceID, &umAPI.RemoveWhatsAppChannelReq{
		InstanceId: instanceID,
		Target:     &umAPI.RemoveWhatsAppChannelReq_UserId{UserId: userID},
		Reason:     umAPI.WhatsAppRemovalReason_WHATSAPP_REMOVAL_REASON_UNDELIVERABLE,
	}, "user="+userID)
}

// StopReceived removes the WhatsApp channel of the participant who replied STOP.
func (h *Handler) StopReceived(ctx context.Context, instanceID, phone string) error {
	return h.removeChannel(ctx, instanceID, &umAPI.RemoveWhatsAppChannelReq{
		InstanceId: instanceID,
		Target:     &umAPI.RemoveWhatsAppChannelReq_PhoneNumber{PhoneNumber: phone},
		Reason:     umAPI.WhatsAppRemovalReason_WHATSAPP_REMOVAL_REASON_STOP_KEYWORD,
	}, "phone="+types.MaskPhone(phone))
}

// removeChannel asks user-management to remove the channel. who names the participant in the
// logs, masked. A failure that may pass is returned, so that Meta delivers the notification
// again; one that cannot is an alert, since the opt-out is then lost.
func (h *Handler) removeChannel(ctx context.Context, instanceID string, req *umAPI.RemoveWhatsAppChannelReq, who string) error {
	reason := reasonName(req.Reason)
	callCtx, cancel := context.WithTimeout(ctx, h.callTimeout())
	defer cancel()
	resp, err := h.channels.RemoveWhatsAppChannel(callCtx, req)
	if err != nil {
		code := status.Code(err)
		if retryable(code) {
			logger.Error.Printf("WhatsApp opt-out: instance=%s reason=%s %s not applied yet, code=%s; left to Meta's retry", instanceID, reason, who, code)
			return err
		}
		logger.Error.Printf("WhatsApp opt-out: instance=%s reason=%s %s refused, code=%s", instanceID, reason, who, code)
		logger.Error.Printf("WA_ALERT opt_out_failed instance=%s reason=%s code=%s: user-management refused the removal of the WhatsApp channel; the participant is still reached on WhatsApp", instanceID, reason, code)
		return nil
	}
	outcome := "unchanged"
	if resp.GetChannelRemoved() {
		outcome = "removed"
	}
	logger.Info.Printf("WhatsApp opt-out: instance=%s reason=%s %s outcome=%s", instanceID, reason, who, outcome)
	return nil
}

func (h *Handler) callTimeout() time.Duration {
	if h.CallTimeout > 0 {
		return h.CallTimeout
	}
	return DefaultCallTimeout
}

// retryable tells a failure that a later delivery may get past from one it cannot. Unimplemented
// is retried: it means the other service runs a version without the call, which the deployment
// order rules out and which an update fixes, and Meta keeps the notification meanwhile.
func retryable(code codes.Code) bool {
	switch code {
	case codes.InvalidArgument, codes.PermissionDenied, codes.Unauthenticated,
		codes.FailedPrecondition, codes.NotFound, codes.OutOfRange, codes.AlreadyExists:
		return false
	}
	return true
}

func reasonName(r umAPI.WhatsAppRemovalReason) string {
	switch r {
	case umAPI.WhatsAppRemovalReason_WHATSAPP_REMOVAL_REASON_STOP_KEYWORD:
		return "stop_keyword"
	case umAPI.WhatsAppRemovalReason_WHATSAPP_REMOVAL_REASON_UNDELIVERABLE:
		return "undeliverable"
	}
	return "unknown"
}

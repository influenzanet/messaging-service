package whatsappinbound

// Quick responses: a participant taps a quick-reply button of a template message, such as «Nessun
// sintomo» on the weekly reminder, and the tap is the answer. The button's payload, set in the
// template's binding, is "<quickResponseKey>:<studyKey>" (e.g. "weekly-no-symptoms:influweb").
//
// What messaging does, with its own data and calls:
//
//  1. claims the tap on the archived message (by the hash of its wamid): the message must have
//     been sent within QuickResponseMaxAge and not tapped before;
//  2. reads the account it was sent to, and checks that the tap comes from the account's
//     verified number;
//  3. passes the answer to study-service (SubmitQuickResponse) with all the account's profiles:
//     what the answer means in the survey, and which profiles it is recorded for, is
//     study-service's to decide;
//  4. when study-service took the answer for at least one profile, queues one reply, written from
//     the message template QuickResponseReplyMessageType of the study, stored in messaging's
//     database (not a Meta template: a free-form text, inside the 24-hour window the tap opened).
//
// The participant gets at most one reply per message, however many times they tap: only the
// processing that claimed the tap reaches step 4, and a later tap, or Meta delivering the same one
// again, finds the message already taken.

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/coneno/logger"
	"github.com/influenzanet/go-utils/pkg/api_types"
	"github.com/influenzanet/messaging-service/pkg/templates"
	"github.com/influenzanet/messaging-service/pkg/types"
	"github.com/influenzanet/messaging-service/pkg/whatsappqueue"
	"github.com/influenzanet/messaging-service/pkg/whatsappwebhook"
	studyAPI "github.com/influenzanet/study-service/pkg/api"
	umAPI "github.com/influenzanet/user-management-service/pkg/api"
	"go.mongodb.org/mongo-driver/mongo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// QuickResponseMaxAge is how long after a message was sent a tap on it is still taken in: one
// week, the period of the weekly reminder, so that a tap never answers for a later week than the
// one its message was sent for.
const QuickResponseMaxAge = 7 * 24 * time.Hour

// QuickResponseChannel names WhatsApp as where the answer was given, for study-service.
const QuickResponseChannel = "whatsapp"

// QuickResponseReplyMessageType is the message type of the reply: the message template it is
// written from (stored per study, like the e-mail templates) and the type of the queued message.
const QuickResponseReplyMessageType = "quick-response-reply"

// quickResponsePayload is the payload of a quick-response button: the quick response's key and
// the study's key.
var quickResponsePayload = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,63}):([A-Za-z0-9_-]{1,64})$`)

// QuickResponseStore is the part of messaging's database the quick responses use: the archive of
// sent messages (the claim of a tap), the message templates (the reply) and the outgoing queue.
type QuickResponseStore interface {
	ClaimWhatsAppQuickReply(instanceID, wamid string, sentSince, at int64) (userID string, result types.QuickReplyClaimResult, err error)
	ReleaseWhatsAppQuickReply(instanceID, wamid string, at int64) error
	FindEmailTemplateByType(instanceID string, messageType string, studyKey string) (types.EmailTemplate, error)
	whatsappqueue.Store
}

// UserReader is the user-management call that reads an account.
type UserReader interface {
	GetUser(ctx context.Context, in *umAPI.UserReference, opts ...grpc.CallOption) (*umAPI.User, error)
}

// QuickResponseRecorder is the study-service call that takes a quick response.
type QuickResponseRecorder interface {
	SubmitQuickResponse(ctx context.Context, in *studyAPI.SubmitQuickResponseReq, opts ...grpc.CallOption) (*studyAPI.SubmitQuickResponseResp, error)
}

type quickResponses struct {
	store   QuickResponseStore
	users   UserReader
	studies QuickResponseRecorder
	now     func() time.Time
}

// WithQuickResponses turns on the handling of taps on quick-response buttons.
func (h *Handler) WithQuickResponses(store QuickResponseStore, users UserReader, studies QuickResponseRecorder) *Handler {
	h.quick = &quickResponses{store: store, users: users, studies: studies, now: time.Now}
	return h
}

// Outcomes of a tap, as logged.
const (
	quickOutcomeRecorded       = "recorded"
	quickOutcomeLoggedOnly     = "logged_only"
	quickOutcomeNoAccount      = "no_account"
	quickOutcomePhoneMismatch  = "phone_mismatch"
	quickOutcomeNoProfile      = "no_profile"
	quickOutcomeNotParticipant = "not_participant"
	quickOutcomeUnknown        = "unknown_quick_response"
	quickOutcomeSurveyChanged  = "survey_changed"
	quickOutcomeRefused        = "refused"
	quickOutcomeSubmitFailed   = "submit_failed"
)

// parseQuickResponsePayload reads the payload of a quick-response button; ok is false for any
// other payload.
func parseQuickResponsePayload(payload string) (quickResponseKey, studyKey string, ok bool) {
	m := quickResponsePayload.FindStringSubmatch(payload)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// ButtonTapped acts on a tap on a quick-response button. Like the rest of the handling, it returns
// an error only for a failure before study-service was called that may pass, after releasing its
// claim, so that Meta's retry can act on the tap; anything else is logged.
func (h *Handler) ButtonTapped(ctx context.Context, instanceID string, tap whatsappwebhook.ButtonTap) error {
	masked := types.MaskPhone(tap.Phone)
	quickResponseKey, studyKey, ok := parseQuickResponsePayload(tap.Payload)
	if !ok {
		logger.Info.Printf("WhatsApp button: instance=%s phone=%s outcome=ignored, not a quick-response payload", instanceID, masked)
		return nil
	}
	if h.quick == nil {
		logger.Info.Printf("WhatsApp quick response: instance=%s phone=%s quick_response=%s study=%s outcome=ignored, quick responses are not configured", instanceID, masked, quickResponseKey, studyKey)
		return nil
	}
	if tap.RepliedTo == "" {
		logger.Warning.Printf("WhatsApp quick response: instance=%s phone=%s quick_response=%s study=%s without the message it answers, ignored", instanceID, masked, quickResponseKey, studyKey)
		return nil
	}
	ref := types.WAMIDLogRef(tap.RepliedTo)
	q := h.quick

	now := q.now()
	at := now.Unix()
	userID, claim, err := q.store.ClaimWhatsAppQuickReply(instanceID, tap.RepliedTo, now.Add(-QuickResponseMaxAge).Unix(), at)
	if err != nil {
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s quick_response=%s study=%s could not be claimed: %v", instanceID, ref, quickResponseKey, studyKey, err)
		return err
	}
	if claim != types.QuickReplyClaimed {
		logger.Info.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s quick_response=%s study=%s outcome=%s", instanceID, ref, userID, quickResponseKey, studyKey, claim)
		return nil
	}

	outcome, user, err := q.submit(ctx, h.callTimeout(), instanceID, userID, tap.Phone, quickResponseKey, studyKey, at)
	if err != nil {
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s quick_response=%s study=%s not taken yet, code=%s; left to Meta's retry", instanceID, ref, userID, quickResponseKey, studyKey, status.Code(err))
		if releaseErr := q.store.ReleaseWhatsAppQuickReply(instanceID, tap.RepliedTo, at); releaseErr != nil {
			logger.Error.Printf("WA_ALERT quick_response_lost instance=%s wamid_ref=%s user=%s: the tap could not be released (%v); Meta's retry will find it taken and the participant's answer is lost", instanceID, ref, userID, releaseErr)
		}
		return err
	}
	switch outcome {
	case quickOutcomeRecorded, quickOutcomeLoggedOnly:
		logger.Info.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s quick_response=%s study=%s outcome=%s", instanceID, ref, userID, quickResponseKey, studyKey, outcome)
		q.reply(instanceID, ref, user, tap.Phone, quickResponseKey, studyKey, at)
	case quickOutcomeUnknown, quickOutcomeSurveyChanged, quickOutcomeRefused, quickOutcomeSubmitFailed:
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s quick_response=%s study=%s outcome=%s", instanceID, ref, userID, quickResponseKey, studyKey, outcome)
	default:
		logger.Warning.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s phone=%s quick_response=%s study=%s outcome=%s", instanceID, ref, userID, masked, quickResponseKey, studyKey, outcome)
	}
	return nil
}

// submit checks the account and passes the answer to study-service. It returns the outcome and
// the account, or an error for a failure before study-service was called that may pass. A failed
// call to study-service is not retried: the answer may have been taken before the failure was
// seen, and a retry could take it twice.
func (q *quickResponses) submit(ctx context.Context, timeout time.Duration, instanceID, userID, phone, quickResponseKey, studyKey string, at int64) (string, *umAPI.User, error) {
	if userID == "" {
		return quickOutcomeNoAccount, nil, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	user, err := q.users.GetUser(callCtx, &umAPI.UserReference{
		Token:      &api_types.TokenInfos{Id: userID, InstanceId: instanceID},
		UserId:     userID,
		InstanceId: instanceID,
	})
	cancel()
	if err != nil {
		// user-management answers a missing account with Internal "not found".
		if st := status.Convert(err); st.Code() == codes.NotFound || (st.Code() == codes.Internal && st.Message() == "not found") {
			return quickOutcomeNoAccount, nil, nil
		}
		if retryable(status.Code(err)) {
			return "", nil, err
		}
		return quickOutcomeRefused, nil, nil
	}
	if whatsappqueue.VerifiedPhone(user) != phone {
		return quickOutcomePhoneMismatch, user, nil
	}
	profileIDs := make([]string, 0, len(user.GetProfiles()))
	for _, p := range user.GetProfiles() {
		profileIDs = append(profileIDs, p.GetId())
	}
	if len(profileIDs) == 0 {
		return quickOutcomeNoProfile, user, nil
	}

	callCtx, cancel = context.WithTimeout(ctx, timeout)
	resp, err := q.studies.SubmitQuickResponse(callCtx, &studyAPI.SubmitQuickResponseReq{
		InstanceId:       instanceID,
		StudyKey:         studyKey,
		UserId:           userID,
		ProfileIds:       profileIDs,
		QuickResponseKey: quickResponseKey,
		Channel:          QuickResponseChannel,
		AnsweredAt:       at,
		Language:         user.GetAccount().GetPreferredLanguage(),
	})
	cancel()
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			return quickOutcomeUnknown, user, nil
		case codes.FailedPrecondition:
			return quickOutcomeSurveyChanged, user, nil
		case codes.InvalidArgument:
			return quickOutcomeRefused, user, nil
		}
		logger.Error.Printf("WhatsApp quick response: instance=%s user=%s quick_response=%s study=%s call to study-service failed, code=%s", instanceID, userID, quickResponseKey, studyKey, status.Code(err))
		return quickOutcomeSubmitFailed, user, nil
	}
	outcome := quickOutcomeNotParticipant
	for _, r := range resp.GetResults() {
		switch r.GetOutcome() {
		case studyAPI.SubmitQuickResponseResp_RECORDED:
			outcome = quickOutcomeRecorded
		case studyAPI.SubmitQuickResponseResp_LOGGED_ONLY:
			if outcome != quickOutcomeRecorded {
				outcome = quickOutcomeLoggedOnly
			}
		}
	}
	return outcome, user, nil
}

// reply queues the reply to a tap study-service took, written from the study's reply template in
// the participant's language. Without a template, no reply is sent: uploading the template turns
// the reply on. A failure is logged and not retried: the answer is taken, and a retry of the tap
// would find it taken.
func (q *quickResponses) reply(instanceID, ref string, user *umAPI.User, phone, quickResponseKey, studyKey string, at int64) {
	userID := user.GetId()
	tDef, err := q.store.FindEmailTemplateByType(instanceID, QuickResponseReplyMessageType, studyKey)
	if errors.Is(err, mongo.ErrNoDocuments) {
		logger.Info.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s no %s template for study %s, no reply sent", instanceID, ref, userID, QuickResponseReplyMessageType, studyKey)
		return
	}
	if err != nil {
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s reply template not read, no reply sent: %v", instanceID, ref, userID, err)
		return
	}
	text, lang, err := templates.TextTranslation(tDef, user.GetAccount().GetPreferredLanguage())
	if err == nil {
		text, err = templates.ResolveTextTemplate(QuickResponseReplyMessageType+lang, text, map[string]string{
			"studyKey":         studyKey,
			"quickResponseKey": quickResponseKey,
			"language":         lang,
		})
	}
	if err != nil {
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s reply template %s of study %s not usable, no reply sent: %v", instanceID, ref, userID, QuickResponseReplyMessageType, studyKey, err)
		return
	}
	msg := whatsappqueue.TextMessage(QuickResponseReplyMessageType, userID, phone, lang, text, at)
	if _, err := whatsappqueue.Queue(q.store, instanceID, msg); err != nil {
		logger.Error.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s reply not queued: %v", instanceID, ref, userID, err)
		return
	}
	logger.Info.Printf("WhatsApp quick response: instance=%s wamid_ref=%s user=%s reply queued (%s)", instanceID, ref, userID, lang)
}

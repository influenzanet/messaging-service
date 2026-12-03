package whatsappinbound

import (
	"context"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/influenzanet/messaging-service/pkg/dbs/messagedb"
	"github.com/influenzanet/messaging-service/pkg/types"
	studyAPI "github.com/influenzanet/study-service/pkg/api"
	umAPI "github.com/influenzanet/user-management-service/pkg/api"
	"go.mongodb.org/mongo-driver/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	quickStudy   = "influweb"
	quickKey     = "weekly-no-symptoms"
	quickPayload = quickKey + ":" + quickStudy
	quickUser    = "user-q"
	// buttonLabel is the label Meta sends with a tap; it must never reach the logs.
	buttonLabel = "Nessun sintomo"
	replyIT     = "Grazie! L'abbiamo registrata per lo studio {{.studyKey}} & co. (Dati di prova: 3,1% dei partecipanti)"
	replyEN     = "Thank you! Answer recorded for the study {{.studyKey}}. (Test data)"
)

// quickNow is the moment the tests' handling sees as now.
var quickNow = time.Unix(1764750000, 0)

// users stands in for user-management's GetUser. errs are returned by the first calls, one each.
type users struct {
	mu    sync.Mutex
	user  *umAPI.User
	errs  []error
	calls int
}

func (u *users) GetUser(_ context.Context, in *umAPI.UserReference, _ ...grpc.CallOption) (*umAPI.User, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	if len(u.errs) > 0 {
		err := u.errs[0]
		u.errs = u.errs[1:]
		return nil, err
	}
	if u.user == nil || in.GetUserId() != u.user.GetId() || in.GetToken().GetId() != in.GetUserId() {
		return nil, status.Error(codes.Internal, "not found")
	}
	return u.user, nil
}

// studies stands in for study-service's SubmitQuickResponse: it answers outcome for every profile,
// or err.
type studies struct {
	mu      sync.Mutex
	outcome studyAPI.SubmitQuickResponseResp_Outcome
	err     error
	calls   []*studyAPI.SubmitQuickResponseReq
}

func (s *studies) SubmitQuickResponse(_ context.Context, in *studyAPI.SubmitQuickResponseReq, _ ...grpc.CallOption) (*studyAPI.SubmitQuickResponseResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, in)
	if s.err != nil {
		return nil, s.err
	}
	resp := &studyAPI.SubmitQuickResponseResp{}
	for _, id := range in.GetProfileIds() {
		resp.Results = append(resp.Results, &studyAPI.SubmitQuickResponseResp_ProfileResult{ProfileId: id, Outcome: s.outcome})
	}
	return resp, nil
}

func (s *studies) taken() []*studyAPI.SubmitQuickResponseReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*studyAPI.SubmitQuickResponseReq(nil), s.calls...)
}

func accountUser() *umAPI.User {
	return &umAPI.User{
		Id:       quickUser,
		Account:  &umAPI.User_Account{PreferredLanguage: "it"},
		Profiles: []*umAPI.Profile{{Id: "profile-main", MainProfile: true}, {Id: "profile-child"}},
		ContactInfos: []*umAPI.ContactInfo{
			{Type: "email", ConfirmedAt: 1, Address: &umAPI.ContactInfo_Email{Email: "a@example.org"}},
			{Type: "phone", ConfirmedAt: 1, Address: &umAPI.ContactInfo_Phone{Phone: senderE164}},
		},
	}
}

type quickFixture struct {
	p       *rig
	archive *messagedb.MessageDBService
	remover *remover
	users   *users
	studies *studies
}

// newQuickHandling is the webhook processing with quick responses on, for an account with two
// profiles, a study-service that takes the answer (logged only), and the study's reply template.
func newQuickHandling(t *testing.T) *quickFixture {
	t.Helper()
	p, archive, r := newTestProcessor(t)
	u := &users{user: accountUser()}
	s := &studies{outcome: studyAPI.SubmitQuickResponseResp_LOGGED_ONLY}
	p.h.WithQuickResponses(archive, u, s)
	p.h.quick.now = func() time.Time { return quickNow }
	saveReplyTemplate(t, archive, "it", map[string]string{"it": replyIT, "en": replyEN})
	return &quickFixture{p: p, archive: archive, remover: r, users: u, studies: s}
}

func saveReplyTemplate(t *testing.T, archive *messagedb.MessageDBService, defaultLang string, texts map[string]string) {
	t.Helper()
	tDef := types.EmailTemplate{MessageType: QuickResponseReplyMessageType, StudyKey: quickStudy, DefaultLanguage: defaultLang}
	for lang, text := range texts {
		tDef.Translations = append(tDef.Translations, types.LocalizedTemplate{Lang: lang, Subject: "-", TemplateDef: base64.StdEncoding.EncodeToString([]byte(text))})
	}
	if _, err := archive.SaveEmailTemplate(testInstance, tDef, false); err != nil {
		t.Fatal(err)
	}
}

func deleteReplyTemplate(t *testing.T, archive *messagedb.MessageDBService) {
	t.Helper()
	if err := archive.DeleteEmailTemplate(testInstance, QuickResponseReplyMessageType, quickStudy); err != nil {
		t.Fatal(err)
	}
}

// queued lists the messages waiting in the outgoing queue.
func queued(t *testing.T, archive *messagedb.MessageDBService) []types.OutgoingWhatsApp {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cur, err := archive.DBClient.Database(archive.DBNamePrefix+testInstance+"_messageDB").Collection("outgoing-whatsapp").Find(ctx, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	var msgs []types.OutgoingWhatsApp
	if err := cur.All(ctx, &msgs); err != nil {
		t.Fatal(err)
	}
	return msgs
}

// tapFrom is a tap on a quick-reply button, in the shape of Meta's notification.
func tapFrom(from, buttonPayload, repliedTo string) obj {
	m := obj{"from": from, "id": "wamid.tap", "timestamp": "1731900000", "type": "button",
		"button": obj{"payload": buttonPayload, "text": buttonLabel}}
	if repliedTo != "" {
		m["context"] = obj{"from": "390000000000", "id": repliedTo}
	}
	return m
}

// A tap on a quick-response button is passed to study-service with all the account's profiles,
// and answered with one reply written from the study's template in the participant's language;
// a second tap on the same message passes nothing and queues nothing.
// Fails if study-service gets another account, study, quick response, channel, time or language,
// or not every profile; if the reply is not the template's text, filled in, to the sender; or if
// a second tap acts again.
func TestQuickResponseIsPassedToStudyServiceAndAnswered(t *testing.T) {
	f := newQuickHandling(t)
	wamid := realisticWAMID(senderDigits, "QUICK0123456789ABC")
	archiveSent(t, f.archive, wamid, quickUser)

	logged := captureLogs(t, func() {
		process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
	})

	calls := f.studies.taken()
	if len(calls) != 1 {
		t.Fatalf("%d calls to study-service, want 1; logs: %s", len(calls), logged)
	}
	c := calls[0]
	if c.InstanceId != testInstance || c.StudyKey != quickStudy || c.UserId != quickUser || c.QuickResponseKey != quickKey ||
		c.Channel != "whatsapp" || c.AnsweredAt != quickNow.Unix() || c.Language != "it" {
		t.Errorf("call %v", c)
	}
	if len(c.ProfileIds) != 2 || c.ProfileIds[0] != "profile-main" || c.ProfileIds[1] != "profile-child" {
		t.Errorf("profiles %v, want every profile of the account", c.ProfileIds)
	}
	if !strings.Contains(logged, "outcome=logged_only") {
		t.Errorf("logs %q, want outcome=logged_only", logged)
	}

	msgs := queued(t, f.archive)
	if len(msgs) != 1 {
		t.Fatalf("%d messages queued, want the reply", len(msgs))
	}
	reply := msgs[0]
	wantText := strings.ReplaceAll(replyIT, "{{.studyKey}}", quickStudy)
	if reply.Text != wantText || reply.TemplateName != "" || reply.MessageType != QuickResponseReplyMessageType ||
		reply.ToPhoneNumber != senderE164 || reply.UserID != quickUser || reply.Lang != "it" || reply.AddedAt != quickNow.Unix() {
		t.Errorf("reply %+v, want the Italian template text %q to the sender", reply, wantText)
	}
	if row := archived(t, f.archive, wamid); row.QuickReplyAt != quickNow.Unix() {
		t.Errorf("quickReplyAt=%d, want %d", row.QuickReplyAt, quickNow.Unix())
	}
	requireCalls(t, f.remover)

	t.Run("a second tap on the same message acts no more", func(t *testing.T) {
		logged := captureLogs(t, func() {
			process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
		})
		if n := len(f.studies.taken()); n != 1 {
			t.Errorf("%d calls to study-service, want still 1", n)
		}
		if n := len(queued(t, f.archive)); n != 1 {
			t.Errorf("%d messages queued, want still 1", n)
		}
		if !strings.Contains(logged, "outcome=already_taken") {
			t.Errorf("logs %q, want outcome=already_taken", logged)
		}
	})
}

// A response study-service saved is answered like one it only logged.
// Fails if a RECORDED answer gets no reply.
func TestQuickResponseRecordedIsAnswered(t *testing.T) {
	f := newQuickHandling(t)
	f.studies.outcome = studyAPI.SubmitQuickResponseResp_RECORDED
	wamid := realisticWAMID(senderDigits, "RECORD0123456789AB")
	archiveSent(t, f.archive, wamid, quickUser)
	logged := captureLogs(t, func() {
		process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
	})
	if !strings.Contains(logged, "outcome=recorded") || len(queued(t, f.archive)) != 1 {
		t.Errorf("logs %q, queued %d; want recorded and one reply", logged, len(queued(t, f.archive)))
	}
}

// Every case where the tap must not be taken, or study-service does not take it: it is logged,
// and nothing is queued; study-service is called only once the account checks pass.
// Fails if a reply is queued, if study-service is called when it must not be, or if the outcome
// is not logged.
func TestQuickResponseNotTaken(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, f *quickFixture, wamid string)
		tap        func(wamid string) obj
		studyCalls int
		outcome    string
	}{
		{"the tap comes from another number than the account's",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.users.user.ContactInfos[1].Address = &umAPI.ContactInfo_Phone{Phone: "+393339999999"}
			}, nil, 0, "outcome=phone_mismatch"},
		{"the account's phone is not confirmed",
			func(t *testing.T, f *quickFixture, wamid string) { f.users.user.ContactInfos[1].ConfirmedAt = 0 }, nil, 0, "outcome=phone_mismatch"},
		{"the account no longer exists",
			func(t *testing.T, f *quickFixture, wamid string) { f.users.user = nil }, nil, 0, "outcome=no_account"},
		{"the account has no profile",
			func(t *testing.T, f *quickFixture, wamid string) { f.users.user.Profiles = nil }, nil, 0, "outcome=no_profile"},
		{"no profile is an active participant",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.studies.outcome = studyAPI.SubmitQuickResponseResp_NOT_PARTICIPANT
			}, nil, 1, "outcome=not_participant"},
		{"study-service does not know the quick response",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.studies.err = status.Error(codes.NotFound, "unknown")
			}, nil, 1, "outcome=unknown_quick_response"},
		{"the survey changed",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.studies.err = status.Error(codes.FailedPrecondition, "changed")
			}, nil, 1, "outcome=survey_changed"},
		{"study-service refuses the request",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.studies.err = status.Error(codes.InvalidArgument, "x")
			}, nil, 1, "outcome=refused"},
		{"study-service fails",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.studies.err = status.Error(codes.Unavailable, "down")
			}, nil, 1, "outcome=submit_failed"},
		{"the message is older than a week",
			func(t *testing.T, f *quickFixture, wamid string) {
				f.p.h.quick.now = func() time.Time { return time.Now().Add(QuickResponseMaxAge + time.Hour) }
			}, nil, 0, "outcome=too_old"},
		{"the tapped message is not in the archive",
			nil, func(wamid string) obj { return tapFrom(senderDigits, quickPayload, "wamid.unknown") }, 0, "outcome=unknown_message"},
		{"the tap names no message",
			nil, func(wamid string) obj { return tapFrom(senderDigits, quickPayload, "") }, 0, "without the message it answers"},
		{"the message was sent without an account",
			func(t *testing.T, f *quickFixture, wamid string) { archiveSent(t, f.archive, wamid+"X", "") },
			func(wamid string) obj { return tapFrom(senderDigits, quickPayload, wamid+"X") }, 0, "outcome=no_account"},
		{"a payload that is not a quick response",
			nil, func(wamid string) obj { return tapFrom(senderDigits, "something", wamid) }, 0, "not a quick-response payload"},
		{"a quick response key that is not one",
			nil, func(wamid string) obj { return tapFrom(senderDigits, "Weekly No:influweb", wamid) }, 0, "not a quick-response payload"},
		{"a study key that is not one",
			nil, func(wamid string) obj { return tapFrom(senderDigits, quickKey+":in flu/web", wamid) }, 0, "not a quick-response payload"},
		{"an empty study key",
			nil, func(wamid string) obj { return tapFrom(senderDigits, quickKey+":", wamid) }, 0, "not a quick-response payload"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newQuickHandling(t)
			wamid := realisticWAMID(senderDigits, "NOTTAK0123456789AB")
			archiveSent(t, f.archive, wamid, quickUser)
			if c.setup != nil {
				c.setup(t, f, wamid)
			}
			tap := tapFrom(senderDigits, quickPayload, wamid)
			if c.tap != nil {
				tap = c.tap(wamid)
			}
			logged := captureLogs(t, func() {
				process(t, f.p, messages(t, tap))
			})
			if n := len(f.studies.taken()); n != c.studyCalls {
				t.Errorf("%d calls to study-service, want %d", n, c.studyCalls)
			}
			if n := len(queued(t, f.archive)); n != 0 {
				t.Errorf("%d messages queued, want none", n)
			}
			if !strings.Contains(logged, c.outcome) {
				t.Errorf("logs %q, want %q", logged, c.outcome)
			}
			requireCalls(t, f.remover)
		})
	}
}

// A failed call to study-service is not retried: the answer may have been taken before the
// failure was seen. The tap stays taken.
// Fails if Meta is asked to retry, or if the tap is released.
func TestQuickResponseStudyFailureIsNotRetried(t *testing.T) {
	f := newQuickHandling(t)
	f.studies.err = status.Error(codes.DeadlineExceeded, "slow")
	wamid := realisticWAMID(senderDigits, "STFAIL0123456789AB")
	archiveSent(t, f.archive, wamid, quickUser)
	silence(t)
	if err := f.p.Process(context.Background(), messages(t, tapFrom(senderDigits, quickPayload, wamid))); err != nil {
		t.Errorf("error %v, want none: the call is not retried", err)
	}
	if row := archived(t, f.archive, wamid); row.QuickReplyAt == 0 {
		t.Error("the tap was released")
	}
}

// A failure before study-service is called that may pass (user-management unreachable) is left to
// Meta's retry: Process returns an error and the tap is released, so the same notification
// delivered again is passed on, and answered, once.
// Fails if the error is swallowed, if the tap stays taken, or if the retry acts not or twice.
func TestQuickResponseRetryAfterAFailureThatMayPass(t *testing.T) {
	f := newQuickHandling(t)
	f.users.errs = []error{status.Error(codes.Unavailable, "down")}
	wamid := realisticWAMID(senderDigits, "RETRY0123456789ABC")
	archiveSent(t, f.archive, wamid, quickUser)
	body := messages(t, tapFrom(senderDigits, quickPayload, wamid))

	silence(t)
	if err := f.p.Process(context.Background(), body); err == nil {
		t.Fatal("no error, want one so that Meta retries")
	}
	if row := archived(t, f.archive, wamid); row.QuickReplyAt != 0 {
		t.Fatalf("quickReplyAt=%d after the failure, want the tap released", row.QuickReplyAt)
	}
	if n := len(f.studies.taken()); n != 0 {
		t.Fatalf("%d calls to study-service before the retry, want none", n)
	}
	process(t, f.p, body)
	if n := len(f.studies.taken()); n != 1 {
		t.Errorf("%d calls to study-service after the retry, want 1", n)
	}
	if n := len(queued(t, f.archive)); n != 1 {
		t.Errorf("%d replies after the retry, want 1", n)
	}
}

// Deliveries of the same tap processed at the same time act once.
// Fails if the claim is not atomic.
func TestQuickResponseConcurrentTapsActOnce(t *testing.T) {
	f := newQuickHandling(t)
	wamid := realisticWAMID(senderDigits, "CONCUR0123456789AB")
	archiveSent(t, f.archive, wamid, quickUser)
	body := messages(t, tapFrom(senderDigits, quickPayload, wamid))
	silence(t)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = f.p.Process(context.Background(), body)
		}()
	}
	wg.Wait()
	if n := len(f.studies.taken()); n != 1 {
		t.Errorf("%d calls to study-service from 8 concurrent deliveries, want 1", n)
	}
	if n := len(queued(t, f.archive)); n != 1 {
		t.Errorf("%d replies from 8 concurrent deliveries, want 1", n)
	}
}

// The reply follows the study's template: the participant's language, else the template's default
// one; no template means no reply (uploading it turns the reply on); a template that cannot be
// filled in sends nothing rather than a broken text.
// Fails if another translation is used, or if a reply is queued without a usable template.
func TestQuickResponseReplyTemplate(t *testing.T) {
	for _, c := range []struct{ preferred, wantLang, wantText string }{
		{"en", "en", strings.ReplaceAll(replyEN, "{{.studyKey}}", quickStudy)},
		{"it", "it", strings.ReplaceAll(replyIT, "{{.studyKey}}", quickStudy)},
		{"de", "it", strings.ReplaceAll(replyIT, "{{.studyKey}}", quickStudy)},
		{"", "it", strings.ReplaceAll(replyIT, "{{.studyKey}}", quickStudy)},
	} {
		f := newQuickHandling(t)
		f.users.user.Account.PreferredLanguage = c.preferred
		wamid := realisticWAMID(senderDigits, "LANG0123456789ABCD")
		archiveSent(t, f.archive, wamid, quickUser)
		silence(t)
		process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
		msgs := queued(t, f.archive)
		if len(msgs) != 1 || msgs[0].Lang != c.wantLang || msgs[0].Text != c.wantText {
			t.Errorf("preferred %q: queued %+v, want one in %s", c.preferred, msgs, c.wantLang)
		}
	}

	for _, c := range []struct {
		name    string
		setup   func(t *testing.T, archive *messagedb.MessageDBService)
		logLine string
	}{
		{"no template", func(t *testing.T, archive *messagedb.MessageDBService) { deleteReplyTemplate(t, archive) },
			"no quick-response-reply template for study influweb, no reply sent"},
		{"a template that names a value it does not get", func(t *testing.T, archive *messagedb.MessageDBService) {
			deleteReplyTemplate(t, archive)
			saveReplyTemplate(t, archive, "it", map[string]string{"it": "Il {{.weeklyRate}} dei partecipanti"})
		}, "not usable, no reply sent"},
		{"no translation in the language or the default one", func(t *testing.T, archive *messagedb.MessageDBService) {
			deleteReplyTemplate(t, archive)
			saveReplyTemplate(t, archive, "fr", map[string]string{"en": replyEN})
		}, "not usable, no reply sent"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newQuickHandling(t)
			c.setup(t, f.archive)
			wamid := realisticWAMID(senderDigits, "TMPL0123456789ABCD")
			archiveSent(t, f.archive, wamid, quickUser)
			logged := captureLogs(t, func() {
				process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
			})
			if n := len(f.studies.taken()); n != 1 {
				t.Errorf("%d calls to study-service, want 1: the answer is passed on with or without a reply", n)
			}
			if n := len(queued(t, f.archive)); n != 0 {
				t.Errorf("%d replies queued, want none", n)
			}
			if !strings.Contains(logged, c.logLine) {
				t.Errorf("logs %q, want %q", logged, c.logLine)
			}
		})
	}
}

// Without WithQuickResponses, a tap is logged and ignored.
// Fails if it is acted on, or not logged.
func TestQuickResponsesOffByDefault(t *testing.T) {
	p, archive, r := newTestProcessor(t)
	wamid := realisticWAMID(senderDigits, "OFF0123456789ABCDE")
	archiveSent(t, archive, wamid, quickUser)
	logged := captureLogs(t, func() {
		process(t, p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
	})
	if !strings.Contains(logged, "outcome=ignored, quick responses are not configured") {
		t.Errorf("logs %q, want the tap ignored", logged)
	}
	if row := archived(t, archive, wamid); row.QuickReplyAt != 0 {
		t.Errorf("quickReplyAt=%d, want none", row.QuickReplyAt)
	}
	requireCalls(t, r)
}

// The logs name the tapped message by its reference and the number masked: never the raw wamid
// (which holds the number), the number itself, or the button's label.
// Fails if any of them reaches the logs, on a tap taken or refused.
func TestQuickResponseLogsHoldNoPersonalData(t *testing.T) {
	for _, refused := range []bool{false, true} {
		f := newQuickHandling(t)
		wamid := realisticWAMID(senderDigits, "LOGS0123456789ABCD")
		archiveSent(t, f.archive, wamid, quickUser)
		if refused {
			f.users.user.ContactInfos[1].Address = &umAPI.ContactInfo_Phone{Phone: "+393339999999"}
		}
		logged := captureLogs(t, func() {
			process(t, f.p, messages(t, tapFrom(senderDigits, quickPayload, wamid)))
		})
		if !strings.Contains(logged, "wamid_ref="+types.WAMIDLogRef(wamid)) {
			t.Errorf("refused=%v: the logs do not name the message: %q", refused, logged)
		}
		for _, leaked := range []string{wamid, strings.TrimPrefix(wamid, "wamid.")[:16], senderDigits, buttonLabel, "+393339999999"} {
			if strings.Contains(logged, leaked) {
				t.Errorf("refused=%v: the logs hold %q: %q", refused, leaked, logged)
			}
		}
	}
}

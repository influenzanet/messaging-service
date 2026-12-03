package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coneno/logger"
	"github.com/influenzanet/messaging-service/pkg/types"
)

const (
	// WhatsAppHTTPTimeout bounds one call to Meta. The message-scheduler reads it to know how
	// long a send can run, so that its claim window and this timeout cannot drift apart.
	WhatsAppHTTPTimeout = 30 * time.Second
	whatsAppGraphHost   = "https://graph.facebook.com"
	// Graph API version used when WHATSAPP_API_VERSION is not set or not well formed.
	// Meta retires each version about two years after release and silently serves a
	// retired version with the oldest one still available, so keep this current:
	// https://developers.facebook.com/docs/graph-api/changelog (v26.0: released 2026-07-29).
	whatsAppDefaultAPIVersion = "v26.0"
	// maxRetryAfter bounds the Retry-After a response can ask for, so that a bogus header
	// cannot park the sender for days.
	maxRetryAfter = time.Hour
)

var whatsAppAPIVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+$`)

// ResolveAPIVersion returns the Graph API version to call: the configured value when it looks
// like "v26.0", otherwise the default. A malformed value is logged and ignored rather than
// refused, so a typo in the environment cannot stop the service.
func ResolveAPIVersion(configured string) string {
	if configured == "" {
		logger.Info.Printf("WHATSAPP_API_VERSION not set, using %s", whatsAppDefaultAPIVersion)
		return whatsAppDefaultAPIVersion
	}
	if !whatsAppAPIVersionPattern.MatchString(configured) {
		logger.Error.Printf("invalid WHATSAPP_API_VERSION %q, using %s", configured, whatsAppDefaultAPIVersion)
		return whatsAppDefaultAPIVersion
	}
	return configured
}

// parseRetryAfter reads a Retry-After header, either as a number of seconds or as an HTTP
// date measured from now. A missing, malformed or past value is 0, and a value above
// maxRetryAfter is cut to it.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var wait time.Duration
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		wait = time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && value[0] != '-' {
		return maxRetryAfter
	} else if date, dateErr := http.ParseTime(value); dateErr == nil {
		wait = date.Sub(now)
	}
	if wait <= 0 {
		return 0
	}
	if wait > maxRetryAfter {
		return maxRetryAfter
	}
	return wait
}

// WhatsAppClient handles direct communication with the WhatsApp Business API
// for bulk message delivery from the message-scheduler.
type WhatsAppClient struct {
	httpClient    *http.Client
	apiToken      string
	phoneNumberID string
	apiBaseURL    string
}

// NewWhatsAppClient creates a new client instance. Returns nil if token or phoneID are empty.
// apiVersion is the value of WHATSAPP_API_VERSION; see ResolveAPIVersion for how it is read.
func NewWhatsAppClient(token, phoneID, apiVersion string) *WhatsAppClient {
	if token == "" || phoneID == "" {
		return nil
	}
	version := ResolveAPIVersion(apiVersion)
	logger.Info.Printf("WhatsApp Graph API version: %s", version)
	return &WhatsAppClient{
		httpClient:    &http.Client{Timeout: WhatsAppHTTPTimeout},
		apiToken:      token,
		phoneNumberID: phoneID,
		apiBaseURL:    whatsAppGraphHost + "/" + version,
	}
}

// maxAcceptedResponseBytes bounds how much of an accepted send's response is read for the
// message id. Meta's answer is a few hundred bytes.
const maxAcceptedResponseBytes = 64 << 10

// SendTemplateMessage sends a message using a specific WhatsApp template with named parameters,
// and returns the id Meta gave the message (its wamid). A nil error means Meta accepted the
// message, even when the id cannot be read from the response: the id is then empty, and the
// message must not be sent again.
// The flat params map is parsed and validated by parseTemplateParams; see
// whatsapp_template_params.go for the key conventions it recognizes.
func (c *WhatsAppClient) SendTemplateMessage(ctx context.Context, toPhoneNumber, templateName, lang string, params map[string]string) (string, error) {
	template := map[string]interface{}{
		"name": templateName,
		"language": map[string]string{
			"code": lang,
		},
	}

	if len(params) > 0 {
		tp, err := parseTemplateParams(templateName, params)
		if err != nil {
			return "", err
		}
		if components := tp.buildComponents(); len(components) > 0 {
			template["components"] = components
		}
	}

	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"to":                toPhoneNumber,
		"type":              "template",
		"template":          template,
	}

	return c.postMessage(ctx, payload, "SendTemplateMessage",
		fmt.Sprintf("to:%s template:%s lang:%s", types.MaskPhone(toPhoneNumber), templateName, lang))
}

// SendTextMessage sends a free-form text message and returns the id Meta gave it, like
// SendTemplateMessage. Meta delivers it only inside the 24-hour window that a message from the
// recipient opens; outside it, Meta refuses the message (error 131047).
func (c *WhatsAppClient) SendTextMessage(ctx context.Context, toPhoneNumber, text string) (string, error) {
	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                toPhoneNumber,
		"type":              "text",
		"text": map[string]interface{}{
			"preview_url": false,
			"body":        text,
		},
	}
	// The text is not logged: it may say what the participant reported.
	return c.postMessage(ctx, payload, "SendTextMessage",
		fmt.Sprintf("to:%s text:%d chars", types.MaskPhone(toPhoneNumber), len([]rune(text))))
}

// postMessage posts a message payload to Meta and returns the id Meta gave the message. op names
// the operation in the logs and detail describes the message there, without personal data.
func (c *WhatsAppClient) postMessage(ctx context.Context, payload map[string]interface{}, op, detail string) (string, error) {
	apiURL := fmt.Sprintf("%s/%s/messages", c.apiBaseURL, c.phoneNumberID)

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewBuffer(body))
	if err != nil {
		return "", err
	}

	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	req.Header.Set("Content-Type", "application/json")

	logger.Info.Printf("WhatsApp %s -> %s", op, detail)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		sendErr := &WhatsAppSendError{cause: err}
		logger.Error.Printf("WhatsApp %s: %v", op, sendErr)
		return "", sendErr
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		var respObj struct {
			Error struct {
				Code        int    `json:"code"`
				Subcode     int    `json:"error_subcode"`
				IsTransient bool   `json:"is_transient"`
				FbtraceID   string `json:"fbtrace_id"`
			} `json:"error"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&respObj)
		sendErr := &WhatsAppSendError{
			StatusCode: resp.StatusCode, Code: respObj.Error.Code,
			Subcode: respObj.Error.Subcode, IsTransient: respObj.Error.IsTransient,
			FbtraceID:  respObj.Error.FbtraceID,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
		var networkErr net.Error
		if errors.As(decodeErr, &networkErr) || errors.Is(decodeErr, context.Canceled) || errors.Is(decodeErr, io.ErrUnexpectedEOF) {
			// Timeouts/disconnects can occur after the response headers arrive.
			sendErr.cause = decodeErr
		}
		logger.Error.Printf("WhatsApp %s: %v", op, sendErr)
		return "", sendErr
	}
	wamid := acceptedMessageID(resp.Body)
	if wamid == "" {
		// Accepted all the same, so not an error: sending it again would deliver it twice.
		// Its delivery statuses cannot be matched to it. The body is not logged: it echoes
		// the recipient's number.
		logger.Warning.Printf("WhatsApp %s: delivered to API, but the response names no message id", op)
		return "", nil
	}
	// The wamid holds the recipient's number: only its reference is logged, the one the
	// webhook logs with the delivery statuses of this message.
	logger.Info.Printf("WhatsApp %s: delivered to API, wamid_ref=%s", op, types.WAMIDLogRef(wamid))

	return wamid, nil
}

// acceptedMessageID reads the message id from the response to an accepted send,
// {"messages":[{"id":"wamid..."}], ...}, or returns "" when the response names none.
func acceptedMessageID(body io.Reader) string {
	var accepted struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxAcceptedResponseBytes)).Decode(&accepted); err != nil {
		return ""
	}
	if len(accepted.Messages) == 0 {
		return ""
	}
	return strings.TrimSpace(accepted.Messages[0].ID)
}

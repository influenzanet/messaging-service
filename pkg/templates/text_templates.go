package templates

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	textTemplate "text/template"

	"github.com/influenzanet/messaging-service/pkg/types"
)

// TextTranslation is the decoded text of the template's translation for lang, falling back to
// the template's default language, together with the language of the translation used. It is
// for templates that are plain text, such as a WhatsApp reply, not HTML e-mails.
func TextTranslation(tDef types.EmailTemplate, lang string) (text string, translationLang string, err error) {
	tr := GetTemplateTranslation(tDef, lang)
	if tr.Lang == "" {
		return "", "", errors.New("template `" + tDef.MessageType + "` has no translation for `" + lang + "` and none in its default language")
	}
	decoded, err := base64.StdEncoding.DecodeString(tr.TemplateDef)
	if err != nil {
		return "", "", err
	}
	return string(decoded), tr.Lang, nil
}

// ResolveTextTemplate fills a plain-text template with data. Unlike ResolveTemplate, which is for
// HTML e-mails, it escapes nothing: the result is sent as text, where an HTML escape would show
// as written.
func ResolveTextTemplate(tempName string, templateDef string, data map[string]string) (string, error) {
	if strings.TrimSpace(templateDef) == "" {
		return "", errors.New("empty template `" + tempName + "`")
	}
	tmpl, err := textTemplate.New(tempName).Option("missingkey=error").Parse(templateDef)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

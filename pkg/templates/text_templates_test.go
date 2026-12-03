package templates

import (
	"encoding/base64"
	"testing"

	"github.com/influenzanet/messaging-service/pkg/types"
)

// A text template is filled without HTML escaping, and a missing value is an error, not
// "<no value>" in a message to a participant.
// Fails if a character is escaped, or a missing key passes.
func TestResolveTextTemplate(t *testing.T) {
	got, err := ResolveTextTemplate("t", "Grazie! L'82% & altri: {{.rate}} <ok>", map[string]string{"rate": "3,1%"})
	if err != nil || got != "Grazie! L'82% & altri: 3,1% <ok>" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := ResolveTextTemplate("t", "{{.missing}}", map[string]string{}); err == nil {
		t.Error("a missing key was filled in")
	}
	if _, err := ResolveTextTemplate("t", "  ", nil); err == nil {
		t.Error("an empty template was accepted")
	}
}

// The translation in the participant's language is used, else the default language's.
// Fails if another translation is picked, or a template without either is accepted.
func TestTextTranslation(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	tDef := types.EmailTemplate{MessageType: "m", DefaultLanguage: "it", Translations: []types.LocalizedTemplate{
		{Lang: "it", TemplateDef: enc("ciao")},
		{Lang: "en", TemplateDef: enc("hello")},
	}}
	for lang, want := range map[string]string{"en": "hello", "it": "ciao", "de": "ciao", "": "ciao"} {
		text, used, err := TextTranslation(tDef, lang)
		if err != nil || text != want || (want == "hello") != (used == "en") {
			t.Errorf("%q: %q in %q, %v; want %q", lang, text, used, err, want)
		}
	}
	tDef.DefaultLanguage = "fr"
	if _, _, err := TextTranslation(tDef, "de"); err == nil {
		t.Error("no translation in the language or the default one, and no error")
	}
}

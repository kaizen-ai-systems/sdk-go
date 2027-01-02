package kaizen

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// What a caller may see of a value that the API sent. The tenant handles return and
// raise such a value only through these functions. They do what the functions of the
// same names in the TypeScript and Python SDKs do, and the shared contract file
// testdata/tenant_handle_contract.json holds the cases.

const (
	maxHandleMessage     = 500
	maxClarificationText = 2000
	// A shorter secret is compared as a whole. Searched for, it would match everywhere.
	minSearchedSecret = 8

	redacted = "[redacted]"
)

var (
	// \s of JavaScript, which has more than RE2's.
	credentialShapes = []*regexp.Regexp{
		regexp.MustCompile(`kz[tc]_v1\.[\w.~+/=-]+`), regexp.MustCompile(`kz_[A-Za-z0-9]+_[\w-]{8,}`),
		regexp.MustCompile(`Bearer [^\t-\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]+`),
	}
	requestIDForm = regexp.MustCompile(`\A[A-Za-z0-9-]{1,64}\z`)
	codeForm      = regexp.MustCompile(`\A[a-z][a-z0-9_]{0,63}\z`)
	dataNameForm  = regexp.MustCompile(`\A[A-Za-z][A-Za-z0-9_]{0,63}\z`)
)

func isControl(r rune) bool { return r < 0x20 || r >= 0x7f && r <= 0x9f }

func stripControls(text string) string {
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, text)
}

// The bounds of a text count UTF-16 units, as the other SDKs do.
func utf16Width(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

func utf16Len(text string) (units int) {
	for _, r := range text {
		units += utf16Width(r)
	}
	return units
}

// secrets are the credentials that one call has seen. A registry belongs to one call,
// so nothing guards it.
type secrets struct {
	whole    map[string]bool // equal to a text
	searched map[string]bool // in a text
}

func newSecrets(apiKey string) *secrets {
	s := &secrets{whole: map[string]bool{}, searched: map[string]bool{}}
	for _, form := range secretForms(apiKey) {
		s.searched[form] = true
	}
	return s
}

// secretForms returns a credential as it was sent, and as safeText leaves it.
func secretForms(secret string) []string {
	var forms []string
	for _, form := range []string{secret, stripControls(secret)} {
		if form != "" {
			forms = append(forms, form)
		}
	}
	return forms
}

func (s *secrets) add(secret string) {
	for _, form := range secretForms(secret) {
		s.whole[form] = true
		if utf16Len(form) >= minSearchedSecret {
			s.searched[form] = true
		}
	}
}

// snapshot returns a registry of its own that knows what this one knows now.
func (s *secrets) snapshot() *secrets {
	own := newSecrets("")
	for form := range s.whole {
		own.whole[form] = true
	}
	for form := range s.searched {
		own.searched[form] = true
	}
	return own
}

func (s *secrets) in(text string) bool {
	if s.whole[text] {
		return true
	}
	for secret := range s.searched {
		if strings.Contains(text, secret) {
			return true
		}
	}
	for _, shape := range credentialShapes {
		if shape.MatchString(text) {
			return true
		}
	}
	return false
}

// redact returns the text with one marker for each stretch that credentials cover.
func (s *secrets) redact(text string) string {
	type span struct{ from, to int }
	var spans []span
	for secret := range s.searched {
		if secret == "" {
			continue
		}
		for at := 0; at < len(text); at++ {
			next := strings.Index(text[at:], secret)
			if next < 0 {
				break
			}
			at += next
			spans = append(spans, span{at, at + len(secret)})
		}
	}
	for _, shape := range credentialShapes {
		for _, match := range shape.FindAllStringIndex(text, -1) {
			if match[0] < match[1] {
				spans = append(spans, span{match[0], match[1]})
			}
		}
	}
	if len(spans) == 0 {
		return text
	}
	slices.SortFunc(spans, func(a, b span) int {
		if a.from != b.from {
			return a.from - b.from
		}
		return a.to - b.to
	})
	var out strings.Builder
	end := 0
	for _, stretch := range spans {
		if stretch.from >= end {
			out.WriteString(text[end:stretch.from])
			out.WriteString(redacted)
		}
		end = max(end, stretch.to)
	}
	out.WriteString(text[end:])
	return out.String()
}

// safeText returns a text of the API for the caller to read, or the fallback. The
// order matters: a control character can split a credential, and a cut can leave a
// part that no search finds.
func safeText(text string, limit int, s *secrets, fallback string) string {
	text = s.redact(stripControls(text))
	units := 0
	for at, r := range text {
		if units += utf16Width(r); units > limit {
			text = text[:at]
			break
		}
	}
	if s.in(text) {
		return fallback
	}
	return text
}

// safeForm returns a value of the given form that holds no secret, or "".
func safeForm(value string, form *regexp.Regexp, s *secrets) string {
	if !form.MatchString(value) || s.in(value) {
		return ""
	}
	return value
}

func safeRequestID(value string, s *secrets) string { return safeForm(value, requestIDForm, s) }

func safeCode(value string, s *secrets) string { return safeForm(value, codeForm, s) }

// safeOptionID returns an option's id unchanged, or "". The API finds the option by
// these bytes.
func safeOptionID(value string, s *secrets) string {
	if len(value) > 64 || strings.IndexFunc(value, isControl) >= 0 || s.in(value) {
		return ""
	}
	return value
}

func safeRetryAfter(seconds int) int {
	if seconds < 0 || seconds > 86400 {
		return 0
	}
	return seconds
}

// isoDateForm is what an ISO date has to look like. time.Parse also takes an hour of one
// digit and the offsets +24:00 and +00:60.
var isoDateForm = regexp.MustCompile(`\A\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d))?\z`)

var (
	isoDates = []string{"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04Z07:00", "2006-01-02"}
	utcDates = []string{"2 Jan 2006 15:04", "2 Jan 2006 15:04:05", "Mon, 2 Jan 2006 15:04:05"} // in front of UTC or GMT
)

// parseExpiry reads a date with a time zone: RFC 3339, an ISO date, which is in UTC,
// or a date of RFC 1123 in UTC or GMT.
func parseExpiry(value string) (time.Time, bool) {
	layouts := isoDates
	date, utc := strings.CutSuffix(value, " UTC")
	if !utc {
		date, utc = strings.CutSuffix(value, " GMT")
	}
	if utc {
		value, layouts = date, utcDates
	} else if !isoDateForm.MatchString(value) {
		return time.Time{}, false
	}
	for _, layout := range layouts {
		if date, err := time.Parse(layout, value); err == nil {
			return date, true
		}
	}
	return time.Time{}, false
}

// safeExpiry returns a date in ISO form, or "".
func safeExpiry(value string, s *secrets) string {
	date, ok := parseExpiry(value)
	if !ok || s.in(value) {
		return ""
	}
	expiry := date.UTC().Format("2006-01-02T15:04:05.000Z")
	if s.in(expiry) {
		return ""
	}
	return expiry
}

// safeData returns a copy of an error body with safe names, safe texts and safe
// codes. Whatever is nested below the fourth level, or comes after the 32nd member,
// is left out. It is nil for a body that is no object.
func safeData(body []byte, s *secrets) map[string]interface{} {
	if !json.Valid(body) {
		return nil
	}
	data, _ := safeValue(body, 1, s)
	object, _ := data.(map[string]interface{})
	return object
}

const (
	safeDataLevels  = 4
	safeDataMembers = 32
)

func safeValue(raw json.RawMessage, level int, s *secrets) (value interface{}, shown bool) {
	raw = bytes.TrimSpace(raw)
	switch raw[0] {
	case '"':
		return safeJSONText(raw, maxHandleMessage, s, redacted), true
	case '[', '{':
		if level > safeDataLevels {
			return nil, false
		}
	default: // a number, a boolean or null
		err := json.Unmarshal(raw, &value)
		return value, err == nil
	}
	if raw[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return nil, false
		}
		list := []interface{}{}
		for _, item := range items[:min(len(items), safeDataMembers)] {
			if value, shown := safeValue(item, level+1, s); shown {
				list = append(list, value)
			}
		}
		return list, true
	}
	names, members := jsonMembers(raw)
	object, kept := map[string]interface{}{}, 0
	for _, name := range names {
		if !dataNameForm.MatchString(name) || s.in(name) {
			continue
		}
		if kept++; kept > safeDataMembers {
			break
		}
		if name == "code" {
			if code := safeJSONCode(members[name], s); code != "" {
				object[name] = code
			}
		} else if value, shown := safeValue(members[name], level+1, s); shown {
			object[name] = value
		}
	}
	return object, true
}

// jsonMembers returns the members of a valid JSON object and their names in the order
// of the text. A name that stands there twice has its last value.
func jsonMembers(raw []byte) (names []string, members map[string]json.RawMessage) {
	members = map[string]json.RawMessage{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	_, _ = decoder.Token() // the brace
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || decoder.Decode(&value) != nil {
			break
		}
		if _, twice := members[name]; !twice {
			names = append(names, name)
		}
		members[name] = value
	}
	return names, members
}

// onlyMember returns the member of a JSON object that has exactly this name, or nil. ok is
// false when another name differs from it only in its case: encoding/json binds such a
// member to the same field.
func onlyMember(raw json.RawMessage, name string) (value json.RawMessage, ok bool) {
	members, _ := akumaRawMembers(raw)
	for other := range members {
		if other != name && strings.EqualFold(other, name) {
			return nil, false
		}
	}
	return members[name], true
}

// jsonText returns a JSON string. ok is false for any other value and for none.
func jsonText(raw json.RawMessage) (text string, ok bool) {
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	err := json.Unmarshal(raw, &text)
	return text, err == nil
}

func safeJSONText(raw json.RawMessage, limit int, s *secrets, fallback string) string {
	if text, ok := jsonText(raw); ok {
		return safeText(text, limit, s, fallback)
	}
	return fallback
}

func safeJSONCode(raw json.RawMessage, s *secrets) string {
	code, _ := jsonText(raw)
	return safeCode(code, s)
}

// holdsSecret reports whether a name or a text inside a JSON value shows a secret.
func (s *secrets) holdsSecret(raw []byte) bool {
	var value interface{}
	if json.Unmarshal(raw, &value) != nil {
		return true
	}
	var holds func(value interface{}) bool
	holds = func(value interface{}) bool {
		switch value := value.(type) {
		case string:
			return s.in(value)
		case []interface{}:
			for _, item := range value {
				if holds(item) {
					return true
				}
			}
		case map[string]interface{}:
			for name, item := range value {
				if s.in(name) || holds(item) {
					return true
				}
			}
		}
		return false
	}
	return holds(value)
}

// shownBy reports whether a text in a decoded value is a secret. It reads the fields
// themselves, because a MarshalJSON can leave one out.
func (s *secrets) shownBy(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.String:
		return s.in(value.String())
	case reflect.Pointer:
		return s.shownBy(value.Elem())
	case reflect.Slice:
		for i := 0; i < value.Len(); i++ {
			if s.shownBy(value.Index(i)) {
				return true
			}
		}
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if s.shownBy(value.Field(i)) {
				return true
			}
		}
	}
	return false
}

func validTenantID(id string) bool {
	return id != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

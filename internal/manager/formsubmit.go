package manager

import (
	"encoding/json"
	"reflect"

	wire "idp-browser/internal/sessionwire"
)

// readSubmission reads the arguments of browser_submit, if they have the shape of the design (3.3) at every depth: the names as they are written there,
// each once and none besides, the types, and nothing that is empty where it would not be there. What it reads it writes again, and that has to say
// the same: whatever encoding/json overlooks (a name in capitals, a key it does not know, null) is a difference then.
func readSubmission(raw json.RawMessage) (*submission, bool) {
	had, err := strictly(raw)
	a := &submission{}
	if err != nil || json.Unmarshal(raw, a) != nil || a.Fields == nil {
		return nil, false
	}
	if has, err := strictly([]byte(argumentsOf(a))); err != nil || !reflect.DeepEqual(had, has) {
		return nil, false
	}
	switch {
	case !sessionShape.MatchString(a.Session) || !formShape.MatchString(a.Form) || a.Page == "" || a.URL == "" || a.BlankMore < 0 || a.AddedMore < 0:
		return nil, false
	case a.Method != "GET" && a.Method != "POST", a.Repeat != "" && a.Repeat != wasAnswered && a.Repeat != wasUnknown:
		return nil, false
	}
	for _, s := range a.Fields {
		if !fieldShape.MatchString(s.Field) || !s.inShape() {
			return nil, false
		}
	}
	for _, s := range a.Preset {
		if s.Field != "" || s.Kind == "text" || !s.inShape() {
			return nil, false
		}
	}
	for _, x := range a.Added {
		if (x.Value == nil) == (x.Length == 0) || x.Length < 0 {
			return nil, false
		}
	}
	return a, true
}

// again makes what is to be sent from the form as it was read and nothing of the arguments but the values and the button. They have to be the same as
// what comes of that, as a whole: the member has confirmed them, and the pod is told only what is made here.
func (m *Manager) again(s *session, known *read, asked *submission) (*filled, error) {
	mismatch := &failure{code: cMismatch, right: known.given.json}
	button := ""
	if asked.Button != nil {
		button = asked.Button.Field
	}
	g, b, which, err := m.with(s, known.Form, button)
	if err != nil {
		return nil, err
	}
	given, ok := known.values(asked.Fields)
	if !ok || which != "" {
		return nil, mismatch
	}
	out, err := fill(s.id, known.Form, g, b, given, "")
	if err != nil {
		return nil, err
	}
	m.known(s, out, known.given)
	if out.json != argumentsOf(asked) {
		mismatch.right, known.given = out.json, out
		return nil, mismatch
	}
	return out, nil
}

// values is what the fields are to have by the arguments. One that is not among them is blank; where it cannot be, the page's value stays, and the
// arguments are not the same then.
func (known *read) values(asked []shown) (given map[string]answer, ok bool) {
	values := map[string]any{}
	for _, x := range asked {
		if values[x.Field] = x.Value; x.Kind == "tick" {
			values[x.Field] = true
		}
	}
	given = map[string]answer{}
	for _, d := range known.Fields {
		if d.Name == "" || d.ReadOnly || neverFilled(d) {
			continue // take would refuse it
		}
		v, has := values[d.Field]
		one := d.Kind == "radio" || d.Kind == "select" && !d.Multiple
		if !has && one {
			continue
		}
		a, wrong := answer{}, ""
		if has {
			a, wrong = take(d, v)
		}
		if wrong != "" || missing(d, a) {
			return nil, false
		}
		given[d.Field] = a
	}
	return given, true
}

// submissionSchema is the shape for the model. It is only told what to copy; what counts is readSubmission.
func submissionSchema() map[string]any {
	text := func(what string) map[string]any { return map[string]any{"type": "string", "description": what} }
	number := map[string]any{"type": "integer", "minimum": 1, "description": "How many more there are."}
	list := func(items any, most int, what string) map[string]any {
		return map[string]any{"type": "array", "items": items, "maxItems": most, "description": what}
	}
	or := func(what string) map[string]any { // one, or a list of several choices
		return map[string]any{"type": []string{"string", "array"}, "items": map[string]any{"type": "string"}, "description": what}
	}
	field := func(kinds []string, more map[string]any, required ...string) map[string]any {
		props := map[string]any{"label": text("What the page calls the field."), "kind": map[string]any{"type": "string", "enum": kinds},
			"value": or("What is in the field; a list for several choices."), "sends": or("What the website gets for it, where that is something else.")}
		for k, v := range more {
			props[k] = v
		}
		return object(props, append(required, "label", "kind")...)
	}
	return object(map[string]any{
		"session": map[string]any{"type": "string", "pattern": sessionShape.String(), "description": "The browsing session."},
		"page":    text("The address of the page with the form."),
		"url":     text("The address the form is sent to."),
		"form":    map[string]any{"type": "string", "pattern": formShape.String(), "description": "The number of the form."},
		"method":  map[string]any{"type": "string", "enum": []string{"GET", "POST"}},
		"title":   text("What the page calls the form."),
		"button":  object(map[string]any{"field": text("The number of the button."), "label": text("What it says."), "sends": text("What the website gets for it.")}, "field", "label"),
		"fields": list(field([]string{"text", "choice", "choices", "tick"}, map[string]any{"field": text("The number of the field.")}, "field"), wire.MaxControls,
			"Every field that is sent with a value."),
		"blank": list(map[string]any{"type": "string"}, mostBlank, "The fields that stay empty."), "blankMore": number,
		"preset": list(field([]string{"choice", "choices", "tick"}, nil), mostPreset, "What the page has chosen itself, where it cannot be seen."),
		"added": list(object(map[string]any{"name": text("Its name."), "value": text("Its value."), "length": map[string]any{"type": "integer", "minimum": 1, "description": "How long its value is, when that is not shown."}}, "name"), mostAdded,
			"What the page sends besides."), "addedMore": number,
		"repeat": map[string]any{"type": "string", "enum": []string{wasAnswered, wasUnknown}, "description": "There when the member has sent the same before."},
	}, "session", "page", "url", "form", "method", "fields")
}

// What repeat says: the website has answered the same content before, or nobody knows whether it got it.
const (
	wasAnswered = "answered"
	wasUnknown  = "unknown"
)

// inShape: a value and what is sent for it, as the kind has them.
func (s shown) inShape() bool {
	_, one := s.Value.(string)
	_, sends := s.Sends.(string)
	switch s.Kind {
	case "text":
		return one && s.Sends == nil
	case "choice":
		return one && (sends || s.Sends == nil)
	case "choices":
		values, many := texts(s.Value)
		sent, each := texts(s.Sends)
		return many && len(values) > 0 && (s.Sends == nil || each && len(sent) == len(values))
	case "tick":
		return s.Value == nil && sends
	}
	return false
}

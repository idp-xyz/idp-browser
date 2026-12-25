package manager

import (
	"encoding/json"
	"reflect"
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

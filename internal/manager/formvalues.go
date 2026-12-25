package manager

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	wire "idp-browser/internal/sessionwire"
)

// What goes into a field (platform design docs/adr/browser-forms-design.md 3.2). A browser would look at the values before it sends them; nothing
// here goes by way of one, so what it would refuse is refused here, with words the model can do something with.

const nearest = 5 // options that are named to a model that has asked for one there is not

// answer is what a field goes out with: a text, or which of its options.
type answer struct {
	text   string
	picked []int // ascending
}

func (a answer) is(b answer) bool { return a.text == b.text && slices.Equal(a.picked, b.picked) }

// present is what the page has in the field.
func present(d wire.Field) (a answer) {
	a.text = d.Value
	for i, o := range d.Options {
		if o.Chosen {
			a.picked = append(a.picked, i)
		}
	}
	return a
}

// missing: the website asks for something here, and there is nothing. An option that sends nothing is the "please choose" of a list.
func missing(d wire.Field, a answer) bool {
	if chosen[d.Kind] {
		return d.Required && !slices.ContainsFunc(a.picked, func(i int) bool { return d.Kind != "select" || d.Options[i].Sends != "" })
	}
	return d.Required && a.text == ""
}

// optionTexts is what the options of a field are called, to the model and to the member: as they are displayed, and no two the same.
func optionTexts(d wire.Field) []string {
	out, taken := make([]string, len(d.Options)), map[string]bool{}
	for i, o := range d.Options {
		if out[i] = oneLine(o.Text, wire.MaxShort); out[i] == "" {
			out[i] = oneLine(o.Sends, wire.MaxShort)
		}
	}
	all := slices.Clone(out)
	for i, t := range out {
		for n := 2; taken[out[i]] || out[i] != t && slices.Contains(all, out[i]); n++ {
			out[i] = fmt.Sprintf("%s (%d)", t, n)
		}
		taken[out[i]] = true
	}
	return out
}

// take reads what the model wants in a field: v is as strictly gives it. wrong says what is the matter with it: words of this program, and of the page only as quoted has them.
func take(d wire.Field, v any) (a answer, wrong string) {
	switch {
	case d.Name == "":
		return a, "has no name, so what is in it is not sent to the website: leave it out"
	case neverFilled(d):
		return a, "is never filled in here (a password, the number or code of a payment card, a code sent by message, a file): leave it out, and do not ask the member for it"
	case d.ReadOnly:
		return a, "cannot be changed: leave it out"
	case d.Kind == "checkbox":
		switch v {
		case true, "true": // the schema has strings only
			return answer{picked: []int{0}}, ""
		case false, "false":
			return a, ""
		}
		return a, "is a box to tick: its value is true or false"
	case chosen[d.Kind]:
		return choose(d, v)
	}
	s, ok := v.(string)
	if !ok {
		return a, "is a text: its value is a string"
	}
	a.text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s) // it goes out as CRLF, whichever it is
	return a, wrongText(d, a.text)
}

// choose finds the options. Of several the value is a list, or a list written into a string, because the schema of the tool knows only strings.
func choose(d wire.Field, v any) (a answer, wrong string) {
	if s, ok := v.(string); ok && s != "" {
		v = []any{s}
		if list, err := strictly([]byte(s)); err == nil && d.Multiple {
			if _, ok := list.([]any); ok {
				v = list
			}
		}
	}
	want, ok := texts(v)
	if !ok {
		return a, `is a list to choose from: its value is the text of an option, or of several options a list like ["...", "..."]`
	}
	if !d.Multiple && len(want) != 1 {
		return a, "takes exactly one of its options"
	}
	all := optionTexts(d)
	for _, w := range want {
		w = oneLine(w, wire.MaxShort)
		i := slices.Index(all, w)
		if i < 0 {
			i = slices.IndexFunc(all, func(t string) bool { return strings.EqualFold(t, w) })
		}
		if i < 0 {
			return answer{}, "has no option with the text you gave; " + nearestOf(all, w)
		}
		a.picked = append(a.picked, i)
	}
	slices.Sort(a.picked)
	a.picked = slices.Compact(a.picked)
	return a, ""
}

// texts is a list of nothing but strings.
func texts(v any) (out []string, ok bool) {
	list, ok := v.([]any)
	for _, x := range list {
		s, is := x.(string)
		out, ok = append(out, s), ok && is
	}
	return out, ok
}

// nearestOf names the options that have most in common with what was asked for.
func nearestOf(texts []string, want string) string {
	parts := func(s string) map[string]bool { // its characters, and each with the next
		out, r := map[string]bool{}, []rune(strings.ToLower(s))
		for i := range r {
			out[string(r[i])] = true
			out[string(r[i:min(i+2, len(r))])] = true
		}
		return out
	}
	wanted, score := parts(want), map[string]float64{}
	for _, t := range texts {
		has, both := parts(t), 0
		for p := range has {
			if wanted[p] {
				both++
			}
		}
		score[t] = 2 * float64(both) / float64(len(has)+len(wanted)+1)
		if strings.Contains(strings.ToLower(t), strings.ToLower(want)) {
			score[t]++
		}
	}
	near := slices.Clone(texts)
	slices.SortStableFunc(near, func(a, b string) int {
		switch {
		case score[a] > score[b]:
			return -1
		case score[a] < score[b]:
			return 1
		}
		return 0
	})
	near = near[:min(nearest, len(near))]
	for i, t := range near {
		near[i] = quoted(t, 80)
	}
	return fmt.Sprintf("the nearest of its %d are %s", len(texts), strings.Join(near, ", "))
}

// formats are how a value of a kind has to be written: by a layout of package time, or by a pattern.
var formats = map[string]struct {
	layouts []string
	pattern *regexp.Regexp
	say     string
}{
	"number":         {pattern: numeral, say: "is a number: digits, with a point for decimals, and nothing else"},
	"range":          {pattern: numeral, say: "is a number: digits, with a point for decimals, and nothing else"},
	"date":           {layouts: []string{"2006-01-02"}, say: "is a date, written like 2026-12-31"},
	"month":          {layouts: []string{"2006-01"}, say: "is a month, written like 2026-12"},
	"week":           {pattern: regexp.MustCompile(`^\d{4}-W(?:0[1-9]|[1-4]\d|5[0-3])$`), say: "is a week, written like 2026-W01"},
	"time":           {layouts: []string{"15:04", "15:04:05"}, say: "is a time, written like 23:59"},
	"datetime-local": {layouts: []string{"2006-01-02T15:04", "2006-01-02T15:04:05"}, say: "is a date and a time, written like 2026-12-31T23:59"},
	"email":          {pattern: regexp.MustCompile(`^[^\s@]+@[^\s@]+$`), say: "is an e-mail address"},
	"url":            {pattern: regexp.MustCompile(`^(?i:[a-z][a-z0-9+.-]*):\S+$`), say: "is an address with its scheme, like https://"},
	"color":          {pattern: regexp.MustCompile(`^#[0-9a-fA-F]{6}$`), say: "is a colour, written like #0055ff"},
}

var numeral = regexp.MustCompile(`^-?(?:\d+(?:\.\d+)?|\.\d+)(?:[eE][-+]?\d+)?$`)

func wrongText(d wire.Field, s string) string {
	units := len(utf16.Encode([]rune(s))) // as a browser counts
	switch {
	case d.Kind != "textarea" && strings.Contains(s, "\n"):
		return "is a field of one line: no line break can be in its value"
	case strings.ContainsFunc(s, func(c rune) bool { return unicode.IsControl(c) && c != '\n' && c != '\t' || c == utf8.RuneError }):
		return "has a control character in its value, or one that is no character"
	case utf8.RuneCountInString(s) > wire.MaxWritten:
		return fmt.Sprintf("can have at most %d characters", wire.MaxWritten)
	case s == "":
		return "" // whether it may be empty is another question
	case d.MaxLength > 0 && units > d.MaxLength:
		return fmt.Sprintf("can have at most %d characters", d.MaxLength)
	case units < d.MinLength:
		return fmt.Sprintf("needs at least %d characters", d.MinLength)
	}
	f, ok := formats[d.Kind]
	if !ok {
		return ""
	}
	fits := f.pattern != nil && f.pattern.MatchString(s)
	for _, l := range f.layouts {
		t, err := time.Parse(l, s)
		fits = fits || err == nil && t.Format(l) == s // time.Parse takes 9:30 for 09:30
	}
	if !fits {
		return f.say
	}
	if below(d.Kind, s, d.Min) {
		return "has to be at least " + oneLine(d.Min, 40)
	}
	if below(d.Kind, d.Max, s) {
		return "has to be at most " + oneLine(d.Max, 40)
	}
	return ""
}

// below compares two values of a kind that has an order. A bound that is none, or not there, bounds nothing.
func below(kind, a, b string) bool {
	switch kind {
	case "number", "range":
		x, errA := strconv.ParseFloat(a, 64)
		y, errB := strconv.ParseFloat(b, 64)
		return errA == nil && errB == nil && x < y
	case "date", "month", "week", "datetime-local":
		return len(a) == len(b) && a < b
	}
	return false
}

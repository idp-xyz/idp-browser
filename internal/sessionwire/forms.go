package sessionwire

// The two messages about forms (platform design docs/adr/browser-forms-design.md, ADR-0001 D41). The pod says what a form is: facts, and no
// opinion about them. The manager judges whether it may be filled, and writes what the member is asked. Once the member has agreed the
// manager hands the values over, and the pod writes the one request they go out with. The page never has them before.
const (
	PathForm   = "/v1/form"
	PathSubmit = "/v1/submit"
)

const (
	MaxSubmitBody = 32 << 10 // the body of a submit, and of no other message

	MaxForms    = 20        // forms of a document with a number
	MaxControls = 200       // fields and buttons of a form, hidden ones included
	MaxForm     = 256 << 10 // bytes of all the strings of a form
	MaxWritten  = 2000      // characters of a field's value
	MaxValues   = 4 << 10   // bytes of all the values of a submit
	MaxShown    = 40        // characters of a hidden value: of a longer one only the length leaves the pod
)

// FormRef is the body of form.
type FormRef struct {
	Form string `json:"form"` // f1, f2, ...: one form for as long as its document is there
	// Generation says which document is meant: every one since that document began will do.
	Generation int64 `json:"generation"`
}

// Form is a form as it is now. The pod keeps it, with what is hidden in full, until the form is read again or its document is gone; a submit
// is made from that, and never from the page. Every string but the digest, the kinds and the charset is the page's own word, as in Page.
type Form struct {
	Form       string `json:"form"`
	Digest     string `json:"digest"` // of all the pod keeps of it: a submit names it
	Page       string `json:"page"`   // the address the browser has committed
	Generation int64  `json:"generation"`
	Name       string `json:"name,omitempty"`
	Charset    string `json:"charset"` // what it is sent in, by its accept-charset or else its page
	Way        Way    `json:"way"`     // how it goes out without a button
	// Buttons are its submit buttons; it goes out with one of them. Only a form that has none goes out without, and only when it has exactly one
	// text field to be seen, as with the Enter key.
	Buttons []Button `json:"buttons,omitempty"`
	// Fields are what can be seen, each with a number; Unseen the ticks and choices that cannot, and Added all else that goes out with it.
	Fields []Field `json:"fields,omitempty"`
	Unseen []Field `json:"unseen,omitempty"`
	Added  []Added `json:"added,omitempty"`
	// Listeners are where the page listens for the form being submitted: form, ancestor, document, window. What could not be asked without the
	// page noticing counts as listening.
	Listeners []string `json:"listeners,omitempty"`
	Captcha   []string `json:"captcha,omitempty"` // names of the answers to a captcha that are empty
}

// Way is how a form goes out: by its own attributes, or by those a button has in their place.
type Way struct {
	URL     string `json:"url,omitempty"` // as the browser resolves it, whatever its scheme; empty when it is longer than any that may be opened
	Method  string `json:"method"`        // get, post or dialog, as the browser reads the attribute
	Enctype string `json:"enctype"`
	// The attributes as they are written, without white space around them and line breaks in them; empty when there is none.
	RawAction string `json:"rawAction,omitempty"`
	RawMethod string `json:"rawMethod,omitempty"`
}

// Button is a submit button. What it sends itself is Name=Value, of an image Name.x=0 and Name.y=0, and nothing when a button has no name.
type Button struct {
	Button    string `json:"button"` // f1.b1
	Kind      string `json:"kind"`   // submit or image
	Label     string `json:"label,omitempty"`
	Name      string `json:"name,omitempty"`
	Value     string `json:"value,omitempty"`
	Way       Way    `json:"way"`
	Listens   bool   `json:"listens,omitempty"` // the page listens for clicks on it
	Disabled  bool   `json:"disabled,omitempty"`
	Invisible bool   `json:"invisible,omitempty"`
}

// Field is a field of a form: something to write in, or something to choose from. Radio buttons of one name are one field.
type Field struct {
	Field string `json:"field,omitempty"` // f1.1; an Unseen has none
	Kind  string `json:"kind"`            // textarea, select, or the type of the input: text, email, checkbox, radio, password, file, ...
	Label string `json:"label,omitempty"`
	Name  string `json:"name,omitempty"` // one without a name is not sent
	// Value is what is written in it now, Length the characters of one that is longer than MaxWritten, which is not here. A password never is.
	Value    string   `json:"value,omitempty"`
	Length   int      `json:"length,omitempty"`
	Options  []Option `json:"options,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
	Required bool     `json:"required,omitempty"`
	ReadOnly bool     `json:"readOnly,omitempty"`
	// Autocomplete and the attributes that say which values the website takes, as they are written.
	Autocomplete string `json:"autocomplete,omitempty"`
	MaxLength    int    `json:"maxLength,omitempty"`
	MinLength    int    `json:"minLength,omitempty"`
	Min          string `json:"min,omitempty"`
	Max          string `json:"max,omitempty"`
	Step         string `json:"step,omitempty"`
	Pattern      string `json:"pattern,omitempty"`
}

// Option is one thing to choose. A checkbox has one, itself.
type Option struct {
	Text   string `json:"text,omitempty"` // as it is displayed
	Sends  string `json:"sends"`
	Chosen bool   `json:"chosen,omitempty"`
}

// Added is what goes out besides: a hidden field, or a text box that cannot be seen.
type Added struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // hidden, or as in Field
	Value    string `json:"value,omitempty"`
	Length   int    `json:"length,omitempty"` // characters of a value that is longer than MaxShown, and not here
	Required bool   `json:"required,omitempty"`
}

// Submit sends a form as it was read, with these values in the place of the ones it had.
type Submit struct {
	Form   string  `json:"form"`
	Digest string  `json:"digest"`
	Button string  `json:"button,omitempty"`
	Values []Value `json:"values,omitempty"`
}

// Value is what a field gets: Text, or which of its options by their place in the list, none being an answer too.
type Value struct {
	Field  string `json:"field"`
	Text   string `json:"text,omitempty"`
	Chosen []int  `json:"chosen,omitempty"`
}

// What an answer to a submit says about the request. An answer that does not say it, or says something else, is SentUnknown.
const (
	SentNo      = "no"      // it was not let go, and will not be
	SentUnknown = "unknown" // it was let go, and no answer was seen
	SentYes     = "yes"     // the website has answered it
)

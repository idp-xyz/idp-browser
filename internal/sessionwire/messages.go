package sessionwire

import "net/http"

// The paths. All are POST with a JSON object as body ({} where there is nothing to say) except PathIdentity, which is an
// unsigned GET.
const (
	PathIdentity = "/v1/identity"
	PathClaim    = "/v1/claim"
	PathOpen     = "/v1/open"
	PathNavigate = "/v1/navigate"
	PathFollow   = "/v1/follow"
	PathScroll   = "/v1/scroll"
	PathBack     = "/v1/back"
	PathSnapshot = "/v1/snapshot"
	PathLink     = "/v1/link"
	PathExtract  = "/v1/extract"
	PathStatus   = "/v1/status"
	PathClose    = "/v1/close"
)

// MaxBody is the longest body a pod reads; MaxAnswer the longest it sends. The others are how much of a page an answer has:
// Page.Cut and Text.Cut say which of them was met.
const (
	MaxBody   = 16 << 10 // but MaxSubmitBody
	MaxAnswer = 1 << 20

	MaxItems = 4000      // items of a page
	MaxText  = 192 << 10 // bytes of all its strings together, and of an extract
	MaxRefs  = 2000      // different addresses with a ref, in one generation
	MaxNodes = 100_000   // nodes of the document that are looked at
	MaxLong  = 2000      // characters of one text item: a longer text goes on in the next item
	MaxShort = 300       // characters of a title, a link's or a control's text: a longer one is cut
	MaxLoud  = 5         // navigations reported in Page.Stopped
)

// Identity is the answer of GET /v1/identity.
type Identity struct {
	Pod   string `json:"pod"`
	State string `json:"state"` // fresh, claimed or ended
}

// The states of a pod: each is reached once and never left backwards.
const (
	Fresh   = "fresh"
	Claimed = "claimed"
	Ended   = "ended"
)

// Claim makes a fresh pod the session of its envelope.
type Claim struct {
	Proxy        string `json:"proxy"`        // host:port of the egress proxy, port 3128
	Registration string `json:"registration"` // the id of the session's registration there
	Token        string `json:"token"`
	LifeMs       int64  `json:"lifeMs"`   // the pod ends itself after this: 1 s to 60 min
	IdleMs       int64  `json:"idleMs"`   // and when no signed message has come for this long: 1 s to 60 min
	ActionMs     int64  `json:"actionMs"` // every action is answered within this: 1 s to 30 s, and below the window the manager opens
}

// Address is the body of open and navigate. The member has confirmed URL: the pod cannot know it, the manager vouches for it.
type Address struct {
	URL string `json:"url"`
}

// Ref is the body of follow and link.
type Ref struct {
	Ref        string `json:"ref"` // e1, e2, ...
	Generation int64  `json:"generation"`
}

// Empty is the body of the others.
type Empty struct{}

// Page is the answer of open, navigate, follow, scroll, back, snapshot and submit. Every string in Title and Items is the page's own
// word: data, not neutralised, only bounded and free of control characters.
type Page struct {
	URL        string `json:"url"` // the address the browser has committed
	Title      string `json:"title"`
	Status     int    `json:"status,omitempty"` // of the document's HTTP answer
	Generation int64  `json:"generation"`
	// PageVisible: the page could notice this action. It goes by the kind of the message: the manager opens the network before it
	// sends one that loads, and a page that keeps trying sees that, whatever the pod then answers. SameDocument: the action stayed in the document,
	// as following a link to a fragment does.
	PageVisible  bool `json:"pageVisible"`
	SameDocument bool `json:"sameDocument,omitempty"`
	// Settled is false when the page had not finished loading, or gone quiet, when it was read.
	Settled bool   `json:"settled"`
	Items   []Item `json:"items"`
	// Refs is how many refs there are in this generation, those of its earlier answers included: what a follow could choose
	// between. The manager charges each follow by it.
	Refs int `json:"refs"`
	// Cut names what the page had more of: items, text, refs, nodes, time, forms.
	Cut []string `json:"cut,omitempty"`
	// PopupsClosed and Stopped are what the page tried since the last answer that had them: windows it wanted to open, and
	// navigations of its own that were stopped before they were sent.
	PopupsClosed int       `json:"popupsClosed,omitempty"`
	Stopped      []Stopped `json:"stopped,omitempty"`
	// RequestsRefused is how many requests this page wanted to make beyond what a page may (as many as a render of layer 1).
	RequestsRefused int `json:"requestsRefused,omitempty"`
	// Challenge is set when the page is a captcha or a refusal instead of the page, as layer 1 judges it (blocked_by_site).
	Challenge string `json:"challenge,omitempty"`
	Sent      string `json:"sent,omitempty"` // only of submit
}

// Item is one piece of the document, in reading order.
type Item struct {
	Role  string `json:"role"` // heading, text, link, button, input, image, frame; form, which stands where a form begins
	Text  string `json:"text,omitempty"`
	Level int    `json:"level,omitempty"` // of a heading, and of a link inside one
	Kind  string `json:"kind,omitempty"`  // of an input: text, checkbox, select, ...
	// Ref of a link that can be followed; within one generation a ref is one address, and an address one ref. Of a form its number.
	Ref    string `json:"ref,omitempty"`
	Host   string `json:"host,omitempty"`   // of a link that leaves the confirmed site, and of a frame, whose content is not here
	Cut    bool   `json:"cut,omitempty"`    // Text was longer
	Fields int    `json:"fields,omitempty"` // of a form: how many of its fields can be seen
}

// Stopped is a navigation the page wanted.
type Stopped struct {
	Code Code   `json:"code"`
	Host string `json:"host,omitempty"`
}

// Link is the answer of link: the address exactly as follow would open it.
type Link struct {
	Ref     string `json:"ref"`
	URL     string `json:"url"`
	OffSite bool   `json:"offSite,omitempty"` // follow would be refused, navigate needs the member
}

// Text is the answer of extract.
type Text struct {
	URL        string   `json:"url"`
	Title      string   `json:"title"`
	Status     int      `json:"status,omitempty"`
	Generation int64    `json:"generation"`
	Text       string   `json:"text"` // blocks on lines of their own, the cells of a row separated by a tab
	Cut        []string `json:"cut,omitempty"`
}

// Status is the answer of status, claim and close.
type Status struct {
	Pod        string `json:"pod"`
	State      string `json:"state"`
	Busy       bool   `json:"busy,omitempty"` // an action is under way
	Site       string `json:"site,omitempty"` // the confirmed site
	Generation int64  `json:"generation,omitempty"`
	Ended      string `json:"ended,omitempty"` // why
}

// The reasons a session ended.
const (
	EndClosed  = "closed"
	EndLife    = "expired"
	EndIdle    = "idle"
	EndMemory  = "memory"
	EndBrowser = "browser_failed" // the browser, or the page's process or tab, is gone
	EndClaim   = "claim_failed"
	EndStop    = "stopped" // the pod was told to stop from outside
	EndFault   = "fault"   // a mistake of the pod itself; its log says more
)

// Failure is every answer that is not a 200: {"error": {...}}. Nothing in it is a page's own word but Host and Address, which
// have passed the address parser.
type Failure struct {
	Error Problem `json:"error"`
}

// Problem says what went wrong.
type Problem struct {
	Code Code   `json:"code"`
	Host string `json:"host,omitempty"` // off_site and the like: the host the navigation was for, never its path
	// Address comes with bad_address: the form of the address that may be asked for (and confirmed) instead.
	Address string `json:"address,omitempty"`
	Detail  string `json:"detail,omitempty"` // a fixed word more: a net error of the browser, a reason of the proxy
	Ended   string `json:"ended,omitempty"`  // session_ended: why
	// PageVisible is Page.PageVisible of an action that failed: true for every message of a kind that loads, refusals included.
	PageVisible bool `json:"pageVisible,omitempty"`
	// Sent is in every answer to a submit; Status is that of the website's answer to it, if one was seen.
	Sent   string `json:"sent,omitempty"`
	Status int    `json:"status,omitempty"`
}

// Code is a reason code, and an error.
type Code string

func (c Code) Error() string { return string(c) }

// The reason codes.
const (
	// the envelope (401)
	Unsigned     Code = "unsigned"
	BadSignature Code = "bad_signature"
	BadEnvelope  Code = "bad_envelope"
	WrongPod     Code = "wrong_pod"
	Expired      Code = "expired"
	ValidTooLong Code = "valid_too_long"
	WrongRequest Code = "wrong_request" // signed for another method, path or body
	Replayed     Code = "replayed"
	WrongSession Code = "wrong_session"
	// the message and the state of the pod
	NotFound       Code = "not_found"
	BadRequest     Code = "bad_request"
	NotClaimed     Code = "not_claimed"
	AlreadyClaimed Code = "already_claimed" // the manager raises an alarm: somebody claimed the pod before it
	ClaimFailed    Code = "claim_failed"    // the pod ends
	SessionEnded   Code = "session_ended"
	TooLarge       Code = "answer_too_large" // more than MaxAnswer: a mistake of the pod, which bounds what it builds
	Busy           Code = "busy"             // another action of this session is under way
	// the address and the navigation rule
	BadAddress        Code = "bad_address"        // not an address in the form that may be confirmed; Address has it, if there is one
	NotAllowed        Code = "not_allowed"        // not a public http(s) address, or one the egress proxy refuses
	OffSite           Code = "off_site"           // outside the confirmed site
	Downgrade         Code = "downgrade"          // from https to http
	RobotsDisallowed  Code = "robots_disallowed"  // the site's robots.txt says no
	RobotsUnreachable Code = "robots_unreachable" // it cannot be read, which means no (idp-web's rule)
	NoWindow          Code = "no_window"          // the page wanted to navigate while no action was under way (only in Page.Stopped)
	// refs and pages
	StaleRef    Code = "stale_ref" // of an older generation
	NoSuchRef   Code = "no_such_ref"
	NoPage      Code = "no_page"     // nothing is open: the last navigation failed, or none was made
	NoPrevious  Code = "no_previous" // back: this is the first page of the site
	NotAPage    Code = "not_a_page"  // a file, an empty answer: the browser made no page of it
	LoadFailed  Code = "load_failed"
	LoadTimeout Code = "load_timeout" // nothing had come when the action's time was over
	PageStuck   Code = "page_stuck"   // the page does not answer, or does not hold still
	// forms
	FormUnsupported Code = "form_unsupported" // it goes out in a way the pod cannot write; Detail says which
	FormCharset     Code = "form_charset"     // not in UTF-8
	FormInsecure    Code = "form_insecure"    // its page, or where it goes, is not https
	FormTooLong     Code = "form_too_long"    // more strings than MaxForm, or an address longer than any that is opened
	RedirectResends Code = "redirect_resends" // the website's answer would have the browser send the values again, somewhere else
	AnswerNotShown  Code = "answer_not_shown" // the browser asked a second time instead of showing the answer to the first
)

// HTTPStatus of a code.
func HTTPStatus(c Code) int {
	switch c {
	case Unsigned, BadSignature, BadEnvelope, WrongPod, Expired, ValidTooLong, WrongRequest, Replayed, WrongSession:
		return http.StatusUnauthorized
	case NotFound:
		return http.StatusNotFound
	case BadRequest:
		return http.StatusBadRequest
	case NotClaimed, AlreadyClaimed, Busy, StaleRef, NoSuchRef, NoPage, NoPrevious:
		return http.StatusConflict
	case SessionEnded:
		return http.StatusGone
	case BadAddress, NotAllowed, OffSite, Downgrade, RobotsDisallowed, RobotsUnreachable, FormUnsupported, FormCharset, FormInsecure, FormTooLong, RedirectResends:
		return http.StatusUnprocessableEntity
	case LoadTimeout, PageStuck:
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

package manager

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestStrictlyReadsWhatIsWrittenAndNothingElse(t *testing.T) {
	got, err := strictly([]byte(` {"a": "\u005bx", "A": 1.0, "b": [true, null, {"c": []}]} `))
	want := map[string]any{"a": "[x", "A": json.Number("1.0"), "b": []any{true, nil, map[string]any{"c": []any{}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v, %#v", err, got)
	}
	for _, bad := range []string{``, `{`, `{"a":1,"a":1}`, `{"a":1,"\u0061":2}`, `[{"b":{"c":1,"c":1}}]`, `{} {}`, `{}x`, `[1,]`, `{"a":}`, `{a:1}`, `'a'`, `"a`, `{"a" 1}`, "\"a\xff\"", strings.Repeat("[", 9) + strings.Repeat("]", 9)} {
		if v, err := strictly([]byte(bad)); err == nil {
			t.Errorf("%q is read as %#v", bad, v)
		}
	}
}

// The decoder reads token by token. Nothing gets through it that is no JSON as a whole.
func TestStrictlyReadsNothingThatIsNoJSON(t *testing.T) {
	const good = `{"a":["x",1,{"b":null}],"c":-2.5}`
	for i := range len(good) + 1 {
		for _, c := range []string{"", ",", ":", "{", "}", "[", "]", `"`, "1", ".", "-", " ", "t", "\\", "\n"} {
			for _, cut := range []int{i, min(i+1, len(good))} {
				s := good[:i] + c + good[cut:]
				if _, err := strictly([]byte(s)); err == nil && !json.Valid([]byte(s)) {
					t.Errorf("%q is read", s)
				}
			}
		}
	}
}

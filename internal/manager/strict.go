package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// errNotStrict: JSON that two readers could understand in two ways, or none at all.
var errNotStrict = errors.New("not strict JSON")

// strictly reads one JSON value and nothing after it, as map[string]any, []any, string, json.Number, bool or nil. A name that is there twice in an
// object is refused at any depth: of two the member's card could show the one, and the other would be sent. encoding/json does not see that.
func strictly(raw []byte) (any, error) {
	if !utf8.Valid(raw) { // the decoder would put another character there
		return nil, errNotStrict
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := strictValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errNotStrict
	}
	return v, nil
}

func strictValue(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	open, nested := t.(json.Delim)
	if err != nil || depth > 6 { // the deepest arguments have four
		return nil, errNotStrict
	}
	if !nested {
		return t, nil
	}
	list, object := []any{}, map[string]any{}
	for d.More() {
		name := ""
		if open == '{' {
			k, err := d.Token()
			if name, _ = k.(string); err != nil {
				return nil, errNotStrict
			}
			if _, twice := object[name]; twice {
				return nil, errNotStrict
			}
		}
		v, err := strictValue(d, depth+1)
		if err != nil {
			return nil, err
		}
		if object[name] = v; open == '[' {
			list = append(list, v)
		}
	}
	if _, err := d.Token(); err != nil {
		return nil, errNotStrict
	}
	if open == '{' {
		return object, nil
	}
	return list, nil
}

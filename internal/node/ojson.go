package node

// ojson.go edits a JSON document without reordering it: the migration drops keys from each
// identity's config.json (3.5.6 step 2) and the node writes its bound address into node.json
// (3.5.3), and both files are read and edited by people and by other programs (ANet Local, ANet
// Inbox), so the members they did not change stay where they were and keep their values exactly
// (numbers as written, no HTML escaping).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// oValue is one JSON value: an object (ordered members), or any other value kept as raw bytes.
type oValue struct {
	obj []oMember // non-nil for an object
	raw json.RawMessage
}

type oMember struct {
	key string
	val *oValue
}

// parseOrdered reads one JSON value from b; anything after it other than white space is an error.
func parseOrdered(b []byte) (*oValue, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	v, err := readOrdered(dec, b)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON value")
	}
	return v, nil
}

func readOrdered(dec *json.Decoder, src []byte) (*oValue, error) {
	start := dec.InputOffset()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); ok && d == '{' {
		v := &oValue{obj: []oMember{}}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			k, ok := kt.(string)
			if !ok {
				return nil, errors.New("object key is not a string")
			}
			if seen[k] {
				return nil, fmt.Errorf("duplicate member %q", k)
			}
			seen[k] = true
			mv, err := readOrdered(dec, src)
			if err != nil {
				return nil, err
			}
			v.obj = append(v.obj, oMember{key: k, val: mv})
		}
		if _, err := dec.Token(); err != nil { // '}'
			return nil, err
		}
		return v, nil
	}
	if d, ok := tok.(json.Delim); ok && d == '[' {
		depth := 1
		for depth > 0 {
			t, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if d, ok := t.(json.Delim); ok {
				if d == '[' || d == '{' {
					depth++
				} else {
					depth--
				}
			}
		}
	}
	end := dec.InputOffset()
	raw := bytes.TrimLeft(src[start:end], " \t\r\n,:")
	return &oValue{raw: append(json.RawMessage(nil), raw...)}, nil
}

// get returns the member key of an object, or nil.
func (v *oValue) get(key string) *oValue {
	if v == nil || v.obj == nil {
		return nil
	}
	for _, m := range v.obj {
		if m.key == key {
			return m.val
		}
	}
	return nil
}

// del removes the member key of an object and reports whether it was there.
func (v *oValue) del(key string) bool {
	if v == nil || v.obj == nil {
		return false
	}
	for i, m := range v.obj {
		if m.key == key {
			v.obj = append(v.obj[:i], v.obj[i+1:]...)
			return true
		}
	}
	return false
}

// set replaces the member key of an object with the JSON encoding of x, or appends it.
func (v *oValue) set(key string, x any) error {
	b, err := marshalNoEscape(x)
	if err != nil {
		return err
	}
	nv := &oValue{raw: b}
	for i, m := range v.obj {
		if m.key == key {
			v.obj[i].val = nv
			return nil
		}
	}
	v.obj = append(v.obj, oMember{key: key, val: nv})
	return nil
}

// encode writes the document indented by two spaces, as json.MarshalIndent does, with a final
// newline. A raw value is re-indented without changing its tokens.
func (v *oValue) encode() ([]byte, error) {
	var buf bytes.Buffer
	if err := v.write(&buf, ""); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func (v *oValue) write(buf *bytes.Buffer, indent string) error {
	if v.obj == nil {
		var out bytes.Buffer
		if err := json.Indent(&out, v.raw, indent, "  "); err != nil {
			return err
		}
		buf.Write(out.Bytes())
		return nil
	}
	if len(v.obj) == 0 {
		buf.WriteString("{}")
		return nil
	}
	buf.WriteString("{\n")
	for i, m := range v.obj {
		k, err := marshalNoEscape(m.key)
		if err != nil {
			return err
		}
		buf.WriteString(indent + "  ")
		buf.Write(k)
		buf.WriteString(": ")
		if err := m.val.write(buf, indent+"  "); err != nil {
			return err
		}
		if i < len(v.obj)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString(indent + "}")
	return nil
}

// marshalNoEscape is json.Marshal without HTML escaping.
func marshalNoEscape(x any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(x); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

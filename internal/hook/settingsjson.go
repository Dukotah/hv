package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// This file is a minimum order-preserving JSON object model, and it exists for
// one reason: hv rewrites a file the USER owns.
//
// encoding/json's map[string]any would be enough to find and replace hv's own
// hook entries, and would also reorder every key in the user's settings.json
// on the way out, because Go marshals a map in sorted key order. A tool that
// silently reorders your config is a tool you stop trusting with your config.
// docs/ROADMAP.md makes it a rule: "never overwrite, reorder or remove an
// entry hv did not author; unknown entries are preserved byte-for-byte."
//
// So: objects keep their key order, and every value hv does not touch stays a
// json.RawMessage and is re-emitted from those exact bytes (re-indented, see
// jsonObject.encode and Installer's byte-identical fallback).

var errNotObject = errors.New("not a JSON object")

type jsonObject struct {
	keys []string
	vals map[string]json.RawMessage
}

func newObject() *jsonObject {
	return &jsonObject{vals: map[string]json.RawMessage{}}
}

func parseObject(b []byte) (*jsonObject, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errNotObject
	}
	o := newObject()
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kt.(string)
		if !ok {
			return nil, fmt.Errorf("object key is %T, not a string", kt)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		o.set(key, raw)
	}
	if _, err := dec.Token(); err != nil { // closing brace
		return nil, err
	}
	// Trailing content after the object is a sign the file is not what we
	// think it is; refuse rather than rewrite it.
	if dec.More() {
		return nil, errors.New("trailing content after the top-level object")
	}
	return o, nil
}

func parseArray(b []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (o *jsonObject) get(key string) (json.RawMessage, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// set replaces a value in place, keeping the key's existing position, or
// appends it when new.
func (o *jsonObject) set(key string, v json.RawMessage) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

func (o *jsonObject) del(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

func (o *jsonObject) len() int { return len(o.keys) }

// encode writes the object with two-space indentation, which is what Claude
// Code itself writes. indent is the prefix already in force at this depth.
func (o *jsonObject) encode(buf *bytes.Buffer, indent string) error {
	if len(o.keys) == 0 {
		buf.WriteString("{}")
		return nil
	}
	inner := indent + "  "
	buf.WriteString("{\n")
	for i, k := range o.keys {
		buf.WriteString(inner)
		// Not json.Marshal: it would spell "&", "<" and ">" in a key as
		// \u0026 and friends (see mustMarshalArray).
		if err := canonicalString(buf, k); err != nil {
			return err
		}
		buf.WriteString(": ")
		if err := writeValue(buf, o.vals[k], inner); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if i < len(o.keys)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString(indent)
	buf.WriteByte('}')
	return nil
}

// writeValue re-emits a raw value at the given indent. The content is the
// user's bytes; only the whitespace between tokens is hv's.
func writeValue(buf *bytes.Buffer, raw json.RawMessage, indent string) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact.Bytes(), indent, "  "); err != nil {
		return err
	}
	buf.Write(out.Bytes())
	return nil
}

// encodeDocument renders a whole settings document, with the trailing newline
// the original had (or one, for a file hv is creating).
func encodeDocument(o *jsonObject, trailingNewline bool) ([]byte, error) {
	var buf bytes.Buffer
	if err := o.encode(&buf, ""); err != nil {
		return nil, err
	}
	if trailingNewline {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

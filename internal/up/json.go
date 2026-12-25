package up

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// A small JSON reader that remembers where every value starts, so an error
// can name the line and column of the field that is wrong, not just the
// byte where encoding/json gave up. It is built on encoding/json's tokenizer:
// the grammar is the standard library's, only the bookkeeping is ours.

// kind is a JSON value's type.
type kind int

const (
	kObject kind = iota
	kArray
	kString
	kNumber
	kBool
	kNull
)

func (k kind) String() string {
	return [...]string{"an object", "a list", "a string", "a number", "true or false", "null"}[k]
}

// value is one JSON value and where it starts.
type value struct {
	kind kind
	pos  Pos

	str  string  // kString
	num  float64 // kNumber
	bool bool    // kBool

	// kObject, in the order written; keyPos is where each key starts.
	keys   []string
	keyPos []Pos
	fields map[string]*value

	items []*value // kArray
}

// Limits on what a file may hold. A checked-in file that passes them is far
// bigger than any real one; one that does not is refused, not half-read.
const (
	// MaxSize is the largest file hv up reads.
	MaxSize = 1 << 20
	// maxDepth bounds nesting, so a hostile file cannot recurse without end.
	maxDepth = 48
)

// lines turns byte offsets into line and column.
type lines struct{ starts []int }

func newLines(b []byte) lines {
	l := lines{starts: []int{0}}
	for i, c := range b {
		if c == '\n' {
			l.starts = append(l.starts, i+1)
		}
	}
	return l
}

func (l lines) pos(off int) Pos {
	lo, hi := 0, len(l.starts)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if l.starts[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return Pos{Line: lo + 1, Col: off - l.starts[lo] + 1}
}

// decoder reads one document into values.
type decoder struct {
	data []byte
	dec  *json.Decoder
	ln   lines
}

// errAt is a syntax problem at a position.
type errAt struct {
	pos Pos
	msg string
}

func (e *errAt) Error() string { return e.msg }

// parseJSON reads exactly one JSON value from data.
func parseJSON(data []byte) (*value, error) {
	d := &decoder{data: data, dec: json.NewDecoder(bytes.NewReader(data)), ln: newLines(data)}
	d.dec.UseNumber()
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	off := d.next()
	if _, err := d.dec.Token(); err != io.EOF {
		return nil, &errAt{pos: d.ln.pos(off), msg: "unexpected text after the end of the document"}
	}
	return v, nil
}

// next is the offset of the next token: past the end of the last one and
// any space or separator after it.
func (d *decoder) next() int {
	off := int(d.dec.InputOffset())
	for off < len(d.data) {
		switch d.data[off] {
		case ' ', '\t', '\r', '\n', ',', ':':
			off++
			continue
		}
		break
	}
	return off
}

func (d *decoder) token() (json.Token, Pos, error) {
	off := d.next()
	t, err := d.dec.Token()
	if err != nil {
		var se *json.SyntaxError
		if errors.As(err, &se) {
			off = int(se.Offset)
			if off > 0 {
				off-- // Offset is just past the byte that was wrong
			}
		}
		if err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
			off = len(d.data)
			err = errors.New("the file ends before the JSON does")
		}
		return nil, d.ln.pos(off), &errAt{pos: d.ln.pos(off), msg: "not valid JSON: " + err.Error()}
	}
	return t, d.ln.pos(off), nil
}

func (d *decoder) value(depth int) (*value, error) {
	t, pos, err := d.token()
	if err != nil {
		return nil, err
	}
	return d.from(t, pos, depth)
}

func (d *decoder) from(t json.Token, pos Pos, depth int) (*value, error) {
	if depth > maxDepth {
		return nil, &errAt{pos: pos, msg: fmt.Sprintf("nested more than %d deep", maxDepth)}
	}
	switch t := t.(type) {
	case json.Delim:
		switch t {
		case '{':
			v := &value{kind: kObject, pos: pos, fields: map[string]*value{}}
			for d.dec.More() {
				kt, kpos, err := d.token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, &errAt{pos: kpos, msg: "expected a field name"}
				}
				if _, dup := v.fields[key]; dup {
					return nil, &errAt{pos: kpos, msg: fmt.Sprintf("%q is given twice", key)}
				}
				fv, err := d.value(depth + 1)
				if err != nil {
					return nil, err
				}
				v.keys = append(v.keys, key)
				v.keyPos = append(v.keyPos, kpos)
				v.fields[key] = fv
			}
			if _, _, err := d.token(); err != nil { // '}'
				return nil, err
			}
			return v, nil
		case '[':
			v := &value{kind: kArray, pos: pos}
			for d.dec.More() {
				iv, err := d.value(depth + 1)
				if err != nil {
					return nil, err
				}
				v.items = append(v.items, iv)
			}
			if _, _, err := d.token(); err != nil { // ']'
				return nil, err
			}
			return v, nil
		}
		return nil, &errAt{pos: pos, msg: fmt.Sprintf("unexpected %q", rune(t))}
	case string:
		return &value{kind: kString, pos: pos, str: t}, nil
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return nil, &errAt{pos: pos, msg: fmt.Sprintf("%s is not a usable number", t)}
		}
		return &value{kind: kNumber, pos: pos, num: f}, nil
	case bool:
		return &value{kind: kBool, pos: pos, bool: t}, nil
	case nil:
		return &value{kind: kNull, pos: pos}, nil
	}
	return nil, &errAt{pos: pos, msg: "unexpected token"}
}

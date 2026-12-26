package proofstatement

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// The limits of what a reader takes, before it knows who signed it: the
// whole note's size, and how deeply objects and lists nest, the outermost
// one counted.
const (
	maxNoteSize  = 1 << 20
	maxNestDepth = 64
)

// decodeStrict reads exactly one JSON value and refuses what readers treat
// differently: text that is not UTF-8, a key twice in one object (compared
// after unescaping), nesting past maxNestDepth, and anything after the
// value. Numbers stay json.Number.
func decodeStrict(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("not UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := strictValue(dec, 1)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the JSON value")
	}
	return v, nil
}

func strictValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, nests := tok.(json.Delim)
	if !nests {
		return tok, nil
	}
	if depth > maxNestDepth {
		return nil, fmt.Errorf("nested more than %d levels deep", maxNestDepth)
	}
	switch delim {
	case '{':
		out := map[string]any{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := kt.(string)
			if !ok {
				return nil, errors.New("an object key that is not a string")
			}
			if _, twice := out[key]; twice {
				return nil, fmt.Errorf("key %q twice", key)
			}
			v, err := strictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = v
		}
		_, err := dec.Token()
		return out, err
	case '[':
		out := []any{}
		for dec.More() {
			v, err := strictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		_, err := dec.Token()
		return out, err
	}
	return nil, fmt.Errorf("unexpected %v", delim)
}

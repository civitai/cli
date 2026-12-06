package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// This file is a small RFC 8785 (JSON Canonicalization Scheme) implementation:
// enough to rebuild a signed registry payload from parsed values, so a
// signature is checked over what the entity MEANS, not over the bytes a relay
// happened to re-serialise it as.
//
//   - Object members are sorted by their names' UTF-16 code units (not by code
//     point, not by UTF-8 bytes: the two differ above U+FFFF).
//   - Strings are escaped minimally: `"`, `\`, and U+0000–U+001F only (the five
//     with short forms use them, the rest \u00xx in lower case). No HTML
//     escaping; U+2028/U+2029 are written raw.
//   - Numbers are written as ECMAScript's Number.prototype.toString does.
//   - Input that is not I-JSON is refused: invalid UTF-8, an escaped lone
//     surrogate, a duplicate member name, a number outside IEEE-754 double.

// canonicalizeJSON parses raw JSON and returns its RFC 8785 form.
func canonicalizeJSON(raw []byte) ([]byte, error) {
	v, err := parseIJSON(raw)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := writeCanonical(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// canonicalize returns the RFC 8785 form of a value tree made of nil, bool,
// string, json.Number, []any and map[string]any (as parseIJSON builds).
func canonicalize(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := writeCanonical(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// parseIJSON parses raw into a value tree, refusing what RFC 8785 cannot
// canonicalise unambiguously. encoding/json silently turns invalid UTF-8 and
// escaped lone surrogates into U+FFFD, so both are checked on the raw bytes
// first.
func parseIJSON(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("jcs: invalid UTF-8")
	}
	if err := checkSurrogateEscapes(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("jcs: trailing data after the JSON value")
	}
	return v, nil
}

// checkSurrogateEscapes refuses a \uD800–\uDFFF escape that is not a high
// surrogate immediately followed by an escaped low one. Backslashes appear only
// inside strings in valid JSON, so walking every escape is enough.
func checkSurrogateEscapes(raw []byte) error {
	hex4 := func(i int) (rune, bool) {
		if i+4 > len(raw) {
			return 0, false
		}
		n, err := strconv.ParseUint(string(raw[i:i+4]), 16, 16)
		return rune(n), err == nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] != 'u' {
			i++ // skip the escaped character (it may be a backslash)
			continue
		}
		r, ok := hex4(i + 2)
		if !ok {
			return errors.New("jcs: malformed \\u escape")
		}
		switch {
		case r >= 0xDC00 && r <= 0xDFFF:
			return errors.New("jcs: lone low surrogate")
		case r >= 0xD800 && r <= 0xDBFF:
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return errors.New("jcs: lone high surrogate")
			}
			lo, ok := hex4(i + 8)
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return errors.New("jcs: lone high surrogate")
			}
			i += 11
		default:
			i += 5
		}
	}
	return nil
}

func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("jcs: %v", err)
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := map[string]any{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, fmt.Errorf("jcs: %v", err)
				}
				k, ok := kt.(string)
				if !ok {
					return nil, errors.New("jcs: object key is not a string")
				}
				if _, dup := obj[k]; dup {
					return nil, fmt.Errorf("jcs: duplicate member %q", k)
				}
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				obj[k] = v
			}
			if _, err := dec.Token(); err != nil { // '}'
				return nil, fmt.Errorf("jcs: %v", err)
			}
			return obj, nil
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if _, err := dec.Token(); err != nil { // ']'
				return nil, fmt.Errorf("jcs: %v", err)
			}
			return arr, nil
		}
		return nil, fmt.Errorf("jcs: unexpected %v", t)
	case json.Number:
		if _, err := formatES6(t); err != nil {
			return nil, err
		}
		return t, nil
	case string, bool, nil:
		return t, nil
	}
	return nil, fmt.Errorf("jcs: unexpected token %T", tok)
}

func writeCanonical(b *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		if !utf8.ValidString(t) {
			return errors.New("jcs: invalid UTF-8")
		}
		writeJCSString(b, t)
	case json.Number:
		s, err := formatES6(t)
		if err != nil {
			return err
		}
		b.WriteString(s)
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			if !utf8.ValidString(k) {
				return errors.New("jcs: invalid UTF-8")
			}
			writeJCSString(b, k)
			b.WriteByte(':')
			if err := writeCanonical(b, t[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("jcs: cannot canonicalise %T", v)
	}
	return nil
}

// lessUTF16 orders two strings by their UTF-16 code units, as RFC 8785 §3.2.3
// requires.
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func writeJCSString(b *bytes.Buffer, s string) {
	const hex = "0123456789abcdef"
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hex[c>>4])
				b.WriteByte(hex[c&0xF])
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

// formatES6 writes a JSON number as ECMAScript's Number::toString(10): the
// shortest round-tripping digits, laid out per ECMA-262 §6.1.6.1.20.
func formatES6(n json.Number) (string, error) {
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return "", fmt.Errorf("jcs: number %s is not an IEEE-754 double", n)
	}
	if f == 0 {
		return "0", nil // -0 too
	}
	neg := f < 0
	if neg {
		f = -f
	}
	// "d.ddddde±XX": the shortest digits that round-trip, and the exponent.
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expStr, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expStr)
	digits := strings.Replace(mant, ".", "", 1)
	k := len(digits)
	nexp := exp + 1 // value = 0.digits × 10^nexp
	var out string
	switch {
	case k <= nexp && nexp <= 21:
		out = digits + strings.Repeat("0", nexp-k)
	case 0 < nexp && nexp <= 21:
		out = digits[:nexp] + "." + digits[nexp:]
	case -6 < nexp && nexp <= 0:
		out = "0." + strings.Repeat("0", -nexp) + digits
	default:
		m := digits[:1]
		if k > 1 {
			m += "." + digits[1:]
		}
		sign := "+"
		if nexp-1 < 0 {
			sign = "-"
		}
		x := nexp - 1
		if x < 0 {
			x = -x
		}
		out = m + "e" + sign + strconv.Itoa(x)
	}
	if neg {
		out = "-" + out
	}
	return out, nil
}

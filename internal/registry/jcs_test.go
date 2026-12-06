package registry

import (
	"math"
	"strconv"
	"testing"
)

// The expected outputs below are literals from RFC 8785 (§3.2.2, §3.2.3,
// Appendix B) and from the dotnet signer's JsonCanonicalizerTests — never
// computed by this package.

func TestJCSNumbersRFC8785AppendixB(t *testing.T) {
	for bits, want := range map[uint64]string{
		0x0000000000000000: "0",
		0x8000000000000000: "0", // -0
		0x0000000000000001: "5e-324",
		0x8000000000000001: "-5e-324",
		0x7fefffffffffffff: "1.7976931348623157e+308",
		0xffefffffffffffff: "-1.7976931348623157e+308",
		0x4340000000000000: "9007199254740992",
		0xc340000000000000: "-9007199254740992",
		0x4430000000000000: "295147905179352830000",
		0x44b52d02c7e14af5: "9.999999999999997e+22",
		0x44b52d02c7e14af6: "1e+23",
		0x44b52d02c7e14af7: "1.0000000000000001e+23",
		0x444b1ae4d6e2ef4e: "999999999999999700000",
		0x444b1ae4d6e2ef4f: "999999999999999900000",
		0x444b1ae4d6e2ef50: "1e+21",
		0x3eb0c6f7a0b5ed8c: "9.999999999999997e-7",
		0x3eb0c6f7a0b5ed8d: "0.000001",
		0x41b3de4355555553: "333333333.3333332",
		0x41b3de4355555554: "333333333.33333325",
		0x41b3de4355555555: "333333333.3333333",
		0x41b3de4355555556: "333333333.3333334",
		0x41b3de4355555557: "333333333.33333343",
		0xbecbf647612f3696: "-0.0000033333333333333333",
		0x43143ff3c1cb0959: "1424953923781206.2",
	} {
		f := math.Float64frombits(bits)
		in := strconv.FormatFloat(f, 'e', -1, 64)
		got, err := canonicalizeJSON([]byte(in))
		if err != nil || string(got) != want {
			t.Errorf("%016x (%s): got %q %v, want %q", bits, in, got, err, want)
		}
	}
}

func TestJCSNumbersDotnetVectors(t *testing.T) {
	for in, want := range map[string]string{
		"0.0":                "0",
		"-0.0":               "0",
		"10.0":               "10",
		"4.5":                "4.5",
		"0.002":              "0.002",
		"0.000001":           "0.000001",
		"1E-07":              "1e-7",
		"1E+21":              "1e+21",
		"1E+23":              "1e+23",
		"5E-324":             "5e-324",
		"-123.456":           "-123.456",
		"333333333.33333329": "333333333.3333333",
		"9007199254740992.0": "9007199254740992",
		"1e20":               "100000000000000000000",
		"1.5e-7":             "1.5e-7",
		"123e-20":            "1.23e-18",
	} {
		got, err := canonicalizeJSON([]byte(in))
		if err != nil || string(got) != want {
			t.Errorf("%s: got %q %v, want %q", in, got, err, want)
		}
	}
}

func TestJCSDocuments(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		// RFC 8785 §3.2.2.
		"rfc8785 example": {
			`{"numbers": [333333333.33333329, 1E30, 4.50, 2e-3, 0.000000000000000000000000001], "string": "\u20ac$\u000F\u000aA'\u0042\u0022\u005c\\\"\/", "literals": [null, true, false]}`,
			"{\"literals\":[null,true,false],\"numbers\":[333333333.3333333,1e+30,4.5,0.002,1e-27],\"string\":\"€$\\u000f\\nA'B\\\"\\\\\\\\\\\"/\"}",
		},
		// RFC 8785 §3.2.3: UTF-16 code-unit order puts the emoji (D83D…)
		// before U+FB33, which code-point or UTF-8 order would not.
		"rfc8785 sorting": {
			`{"\u20ac":"Euro Sign","\r":"Carriage Return","\ufb33":"Hebrew Letter Dalet With Dagesh","1":"One","\ud83d\ude00":"Emoji: Grinning Face","\u0080":"Control","\u00f6":"Latin Small Letter O With Diaeresis"}`,
			"{\"\\r\":\"Carriage Return\",\"1\":\"One\",\"\u0080\":\"Control\",\"ö\":\"Latin Small Letter O With Diaeresis\",\"€\":\"Euro Sign\",\"😀\":\"Emoji: Grinning Face\",\"\ufb33\":\"Hebrew Letter Dalet With Dagesh\"}",
		},
		// dotnet JsonCanonicalizerTests.
		"dotnet sort": {`{"é":1,"a":2,"A":3}`, `{"A":3,"a":2,"é":1}`},
		"dotnet escape": {
			`{"text":"\b\t\n\f\r\"\\` + `\u0019é"}`,
			"{\"text\":\"\\b\\t\\n\\f\\r\\\"\\\\\\u0019é\"}",
		},
		"dotnet nested": {`{"b":[1.0,true,null,"x"],"a":{"y":"z","x":{}}}`, `{"a":{"x":{},"y":"z"},"b":[1,true,null,"x"]}`},
		// No HTML escaping; U+2028/U+2029 and DEL stay raw; an escaped
		// solidus and an escaped "e" are unescaped.
		"no html or separator escaping": {
			`{"s":"<a>&\u2028\u2029\u007f\/\u0065"}`,
			"{\"s\":\"<a>&\u2028\u2029\u007f/e\"}",
		},
		"escaped backslash before u is text": {`"\\ud800"`, `"\\ud800"`},
		"whitespace":                         {" [ 1 , {\n\"a\" : \"b\" } ] ", `[1,{"a":"b"}]`},
	} {
		got, err := canonicalizeJSON([]byte(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", name, got, err, tc.want)
		}
	}
}

func TestJCSRejectsNonIJSON(t *testing.T) {
	for name, in := range map[string]string{
		"invalid utf-8":             "\"\xff\"",
		"invalid utf-8 in key":      "{\"\xc3\":1}",
		"lone high surrogate":       `"\ud800"`,
		"lone low surrogate":        `"\udc00"`,
		"high then non-surrogate":   `"\ud800\u0041"`,
		"high at end":               `"x\ud83d"`,
		"duplicate member":          `{"a":1,"a":2}`,
		"number overflows a double": `1e400`,
		"negative overflow":         `-1e400`,
		"trailing data":             `{} {}`,
		"not json":                  `{"a":}`,
	} {
		if got, err := canonicalizeJSON([]byte(in)); err == nil {
			t.Errorf("%s: accepted, got %q", name, got)
		}
	}
	// Control: a valid surrogate pair is accepted.
	if got, err := canonicalizeJSON([]byte(`"\ud83d\ude00"`)); err != nil || string(got) != `"😀"` {
		t.Errorf("valid pair: %q %v", got, err)
	}
}

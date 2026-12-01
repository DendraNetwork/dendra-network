package hwsend

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The report copies values it does not interpret (the host and card fields of hw-detail.json) the way
// hw_sender.py does: json.loads, then json.dumps of what was read. Writing them back as Python would means
// Python's reader (NaN and Infinity accepted, duplicate keys at their first place with their last value, a
// lone surrogate kept) and Python's writer (float repr, ensure_ascii). This file is both, for the values a
// JSON text can hold.
//
// A decoded value is nil, bool, *big.Int, float64, string, []any or *Object. A string keeps a lone
// surrogate as its three-byte form (WTF-8), so that writing it again gives the escape Python writes.

// Object is a decoded JSON object in Python's dict order: a key repeated keeps its first place, and the
// value read last.
type Object struct {
	keys []string
	vals map[string]any
}

// Get is dict.get.
func (o *Object) Get(k string) any {
	if o == nil {
		return nil
	}
	return o.vals[k]
}

// Has says whether k is a key.
func (o *Object) Has(k string) bool {
	if o == nil {
		return false
	}
	_, ok := o.vals[k]
	return ok
}

// Keys are the keys in order.
func (o *Object) Keys() []string {
	if o == nil {
		return nil
	}
	return o.keys
}

// Len is the number of keys.
func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

func (o *Object) set(k string, v any) {
	if o.vals == nil {
		o.vals = map[string]any{}
	}
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

// NewObject builds an object from key, value pairs, in order.
func NewObject(kv ...any) *Object {
	o := &Object{}
	for i := 0; i+1 < len(kv); i += 2 {
		o.set(kv[i].(string), kv[i+1])
	}
	return o
}

// maxDepth bounds nesting; Python stops at its recursion limit, near a thousand.
const maxDepth = 900

var errSyntax = errors.New("not JSON as Python's json.loads reads it")

type decoder struct {
	s     string
	i     int
	depth int
}

// Loads is json.loads of a text already decoded: the text must be valid UTF-8 (the caller decodes as Python
// does: strictly for a file, with replacement for an HTTP answer) and must not start with a BOM.
func Loads(text string) (any, error) {
	if !utf8.ValidString(text) || strings.HasPrefix(text, string(rune(0xfeff))) {
		return nil, errSyntax
	}
	d := &decoder{s: text}
	d.space()
	v, err := d.value()
	if err != nil {
		return nil, err
	}
	d.space()
	if d.i != len(d.s) {
		return nil, errSyntax
	}
	return v, nil
}

func (d *decoder) space() {
	for d.i < len(d.s) {
		switch d.s[d.i] {
		case ' ', '\t', '\n', '\r':
			d.i++
		default:
			return
		}
	}
}

func (d *decoder) literal(word string) bool {
	if strings.HasPrefix(d.s[d.i:], word) {
		d.i += len(word)
		return true
	}
	return false
}

func (d *decoder) value() (any, error) {
	if d.i >= len(d.s) {
		return nil, errSyntax
	}
	switch c := d.s[d.i]; {
	case c == '"':
		d.i++
		return d.str()
	case c == '{':
		return d.object()
	case c == '[':
		return d.array()
	case d.literal("null"):
		return nil, nil
	case d.literal("true"):
		return true, nil
	case d.literal("false"):
		return false, nil
	case d.literal("NaN"):
		return math.NaN(), nil
	case d.literal("Infinity"):
		return math.Inf(1), nil
	case d.literal("-Infinity"):
		return math.Inf(-1), nil
	case c == '-' || (c >= '0' && c <= '9'):
		return d.number()
	}
	return nil, errSyntax
}

func (d *decoder) deeper() error {
	d.depth++
	if d.depth > maxDepth {
		return errSyntax
	}
	return nil
}

func (d *decoder) object() (any, error) {
	if err := d.deeper(); err != nil {
		return nil, err
	}
	defer func() { d.depth-- }()
	d.i++
	o := &Object{vals: map[string]any{}}
	d.space()
	if d.i < len(d.s) && d.s[d.i] == '}' {
		d.i++
		return o, nil
	}
	for {
		if d.i >= len(d.s) || d.s[d.i] != '"' {
			return nil, errSyntax
		}
		d.i++
		k, err := d.str()
		if err != nil {
			return nil, err
		}
		d.space()
		if d.i >= len(d.s) || d.s[d.i] != ':' {
			return nil, errSyntax
		}
		d.i++
		d.space()
		v, err := d.value()
		if err != nil {
			return nil, err
		}
		o.set(k, v)
		d.space()
		if d.i >= len(d.s) {
			return nil, errSyntax
		}
		switch d.s[d.i] {
		case '}':
			d.i++
			return o, nil
		case ',':
			d.i++
			d.space()
		default:
			return nil, errSyntax
		}
	}
}

func (d *decoder) array() (any, error) {
	if err := d.deeper(); err != nil {
		return nil, err
	}
	defer func() { d.depth-- }()
	d.i++
	out := []any{}
	d.space()
	if d.i < len(d.s) && d.s[d.i] == ']' {
		d.i++
		return out, nil
	}
	for {
		v, err := d.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		d.space()
		if d.i >= len(d.s) {
			return nil, errSyntax
		}
		switch d.s[d.i] {
		case ']':
			d.i++
			return out, nil
		case ',':
			d.i++
			d.space()
		default:
			return nil, errSyntax
		}
	}
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

// number is the C scanner's _match_number: -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?, a fraction or an
// exponent making a float, an integer otherwise. A dot or an exponent mark without digits ends the number
// before it.
func (d *decoder) number() (any, error) {
	start := d.i
	if d.s[d.i] == '-' {
		d.i++
	}
	if d.i >= len(d.s) || !digit(d.s[d.i]) {
		return nil, errSyntax
	}
	if d.s[d.i] == '0' {
		d.i++
	} else {
		for d.i < len(d.s) && digit(d.s[d.i]) {
			d.i++
		}
	}
	float := false
	if d.i+1 < len(d.s) && d.s[d.i] == '.' && digit(d.s[d.i+1]) {
		float = true
		d.i += 2
		for d.i < len(d.s) && digit(d.s[d.i]) {
			d.i++
		}
	}
	if d.i < len(d.s) && (d.s[d.i] == 'e' || d.s[d.i] == 'E') {
		j := d.i + 1
		if j < len(d.s) && (d.s[j] == '+' || d.s[j] == '-') {
			j++
		}
		if j < len(d.s) && digit(d.s[j]) {
			float = true
			for j < len(d.s) && digit(d.s[j]) {
				j++
			}
			d.i = j
		}
	}
	text := d.s[start:d.i]
	if float {
		f, err := strconv.ParseFloat(text, 64)
		var ne *strconv.NumError
		if err != nil && !(errors.As(err, &ne) && ne.Err == strconv.ErrRange) {
			return nil, errSyntax
		}
		return f, nil
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return nil, errSyntax
	}
	return n, nil
}

func hex4(s string) (rune, bool) {
	if len(s) < 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(s[:4], 16, 32)
	return rune(v), err == nil
}

// surrogate is the three-byte form of a lone surrogate (WTF-8): Go strings hold bytes, and Python keeps it.
func surrogate(r rune) string {
	return string([]byte{0xed, byte(0xa0 | ((r >> 6) & 0x1f)), byte(0x80 | (r & 0x3f))})
}

// str is scanstring with strict=True: a control character is refused, a lone surrogate kept.
func (d *decoder) str() (string, error) {
	var b strings.Builder
	for {
		if d.i >= len(d.s) {
			return "", errSyntax
		}
		c := d.s[d.i]
		switch {
		case c == '"':
			d.i++
			return b.String(), nil
		case c < 0x20:
			return "", errSyntax
		case c != '\\':
			b.WriteByte(c)
			d.i++
			continue
		}
		d.i++
		if d.i >= len(d.s) {
			return "", errSyntax
		}
		e := d.s[d.i]
		d.i++
		switch e {
		case '"', '\\', '/':
			b.WriteByte(e)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			r, ok := hex4(d.s[d.i:])
			if !ok {
				return "", errSyntax
			}
			d.i += 4
			if r >= 0xd800 && r <= 0xdbff && strings.HasPrefix(d.s[d.i:], "\\u") {
				if lo, ok := hex4(d.s[d.i+2:]); ok && lo >= 0xdc00 && lo <= 0xdfff {
					d.i += 6
					b.WriteRune(0x10000 + (r-0xd800)<<10 + (lo - 0xdc00))
					continue
				}
			}
			if r >= 0xd800 && r <= 0xdfff {
				b.WriteString(surrogate(r))
			} else {
				b.WriteRune(r)
			}
		default:
			return "", errSyntax
		}
	}
}

// decodeRune reads one code point, a lone surrogate's three-byte form included.
func decodeRune(s string) (rune, int) {
	if len(s) >= 3 && s[0] == 0xed && s[1] >= 0xa0 && s[1] <= 0xbf && s[2] >= 0x80 && s[2] <= 0xbf {
		return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), 3
	}
	return utf8.DecodeRuneInString(s)
}

// Quote is json.dumps of a string with ensure_ascii: every character outside space to tilde is escaped,
// `DEL` included, and a character beyond the `BMP` as its surrogate pair.
func Quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for len(s) > 0 {
		r, n := decodeRune(s)
		s = s[n:]
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r >= 0x20 && r < 0x7f:
				b.WriteRune(r)
			case r < 0x10000:
				fmt.Fprintf(&b, "%cu%04x", 92, r)
			default:
				r -= 0x10000
				fmt.Fprintf(&b, "%cu%04x%cu%04x", 92, 0xd800+(r>>10), 92, 0xdc00+(r&0x3ff))
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// shortest is the shortest decimal digits of f (f finite, not zero) and the place of the decimal point.
func shortest(f float64) (string, int) {
	s := strconv.FormatFloat(math.Abs(f), 'e', -1, 64)
	mant, exp, _ := strings.Cut(s, "e")
	e, _ := strconv.Atoi(exp)
	return strings.Replace(mant, ".", "", 1), e + 1
}

// FloatRepr is Python's repr of a float (format 'r' with a ".0" added): positional when the decimal point
// falls from -3 to 16, else an exponent of at least two digits.
func FloatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f == 0:
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
	}
	digits, point := shortest(f)
	if point <= -4 || point > 16 {
		out := digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		e := point - 1
		es := "+"
		if e < 0 {
			es, e = "-", -e
		}
		return fmt.Sprintf("%s%se%s%02d", sign, out, es, e)
	}
	switch {
	case point <= 0:
		return sign + "0." + strings.Repeat("0", -point) + digits
	case point >= len(digits):
		return sign + digits + strings.Repeat("0", point-len(digits)) + ".0"
	}
	return sign + digits[:point] + "." + digits[point:]
}

// jsonFloat is json.dumps of a float: repr, and NaN, Infinity, -Infinity (allow_nan).
func jsonFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return FloatRepr(f)
}

// Dumps is json.dumps(v, ensure_ascii=True) with the separators given: (",", ":") for the report,
// (", ", ": ") for json.dump's default.
func Dumps(v any, item, key string) string {
	var b strings.Builder
	dump(&b, v, item, key)
	return b.String()
}

func dump(b *strings.Builder, v any, item, key string) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case *big.Int:
		b.WriteString(x.String())
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case uint64:
		b.WriteString(strconv.FormatUint(x, 10))
	case float64:
		b.WriteString(jsonFloat(x))
	case string:
		b.WriteString(Quote(x))
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(item)
			}
			dump(b, e, item, key)
		}
		b.WriteByte(']')
	case *Object:
		b.WriteByte('{')
		for i, k := range x.Keys() {
			if i > 0 {
				b.WriteString(item)
			}
			b.WriteString(Quote(k))
			b.WriteString(key)
			dump(b, x.vals[k], item, key)
		}
		b.WriteByte('}')
	default:
		panic(fmt.Sprintf("hwsend: no JSON form for %T", v))
	}
}

// truthy is Python's bool() of a decoded value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case *big.Int:
		return x.Sign() != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case *Object:
		return x.Len() > 0
	}
	return true
}

// PyStr is Python's str() of a decoded value: a string as it is, anything else as its repr.
func PyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return pyRepr(v)
}

func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case *big.Int:
		return x.String()
	case float64:
		return FloatRepr(x)
	case string:
		return reprString(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *Object:
		parts := make([]string, 0, x.Len())
		for _, k := range x.Keys() {
			parts = append(parts, reprString(k)+": "+pyRepr(x.vals[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

// reprString is Python's repr of a str: single quotes unless the text holds one and no double quote; the
// backslash, the quote, tab, newline and carriage return escaped; any other character that is not printable
// (str.isprintable: letters, marks, numbers, punctuation, symbols and the space) as \x, \u or \U.
func reprString(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for len(s) > 0 {
		r, n := decodeRune(s)
		s = s[n:]
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteByte(q)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r >= 0xd800 && r <= 0xdfff, r < 0x20, r == 0x7f, r >= 0x80 && !unicode.IsPrint(r):
			switch {
			case r < 0x100:
				fmt.Fprintf(&b, "%cx%02x", 92, r)
			case r < 0x10000:
				fmt.Fprintf(&b, "%cu%04x", 92, r)
			default:
				fmt.Fprintf(&b, "%cU%08x", 92, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// pyStrip is str.strip(): the characters str.isspace names, which are Go's spaces and the four separators
// U+001C to U+001F.
func pyStrip(s string) string { return strings.TrimFunc(s, pySpace) }

// pySpace is str.isspace for one character.
func pySpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// decodeReplace is bytes.decode("utf-8", "replace"): each maximal invalid subpart becomes one U+FFFD, as
// Python's decoder replaces them (a truncated sequence is one replacement, a stray byte is one).
func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || n > 1 {
			out.Write(b[i : i+n])
			i += n
			continue
		}
		out.WriteRune(utf8.RuneError)
		i += invalidSpan(b[i:])
	}
	return out.String()
}

// invalidSpan is the length of the maximal subpart of an ill-formed sequence at the start of b (Unicode
// 3.9, table 3-7): the lead byte and the continuation bytes that could still have completed it.
func invalidSpan(b []byte) int {
	c := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xbf)
	switch {
	case c >= 0xc2 && c <= 0xdf:
		need = 1
	case c == 0xe0:
		need, lo = 2, 0xa0
	case c >= 0xe1 && c <= 0xec, c == 0xee, c == 0xef:
		need = 2
	case c == 0xed:
		need, hi = 2, 0x9f
	case c == 0xf0:
		need, lo = 3, 0x90
	case c >= 0xf1 && c <= 0xf3:
		need = 3
	case c == 0xf4:
		need, hi = 3, 0x8f
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(b); k++ {
		x := b[n]
		if k == 0 && (x < lo || x > hi) || k > 0 && (x < 0x80 || x > 0xbf) {
			break
		}
		n++
	}
	return n
}

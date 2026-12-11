package mail

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// This file turns the HTML part of an email into the text a person sees. The
// stored source is untrusted, so the question is always what Mail would draw.

var htmlBlocks = map[string]int{ // 1: a line break, 2: a blank line
	"address": 1, "article": 1, "details": 1, "summary": 1, "aside": 1, "br": 1, "dd": 1, "div": 1, "dl": 1, "dt": 1,
	"footer": 1, "form": 1, "header": 1, "hr": 1, "li": 1, "main": 1, "nav": 1, "section": 1, "tr": 1,
	"blockquote": 2, "h1": 2, "h2": 2, "h3": 2, "h4": 2, "h5": 2, "h6": 2, "ol": 2, "p": 2,
	"pre": 2, "table": 2, "ul": 2,
}

// maxHTMLDepth is how deep the tree walk goes. The parser builds any depth;
// text below this is dropped and the answer is ErrSourceUnsupported.
const maxHTMLDepth = 512

// The principle of this filter: the threat is an instruction the
// person cannot see. So when it is not clear whether Mail shows a text, the
// text is not given. The other mistake, the agent missing something the
// person sees, is the smaller one. But a rule must not blank ordinary mail:
// each rule below has a test that keeps a neighbour visible.
//
// How a style attribute is read (fix round 4): by CSS syntax (comments,
// strings, brackets, escapes, CSS white space, the number grammar), and every
// declaration of a property counts, not the last valid one: "last valid wins"
// needs the code to agree with WebKit on what is valid, and each
// disagreement is a hole. Where any declaration hides, or has a value this
// code cannot work out, the text is not given.

// htmlGoneTags are dropped with everything inside them: what a browser never
// draws, or draws something else for. svg and math go whole: their own
// attributes can hide text in ways this code does not follow (display="none",
// fill="none", <defs>, <desc>, <mphantom>), and text drawn inside a picture is
// not read. noscript, textarea, select, option, button, marquee, picture and
// unknown elements stay visible.
var htmlGoneTags = setOf(
	"head", "script", "style", "title", "template",
	"datalist", "noembed", "noframes", "iframe", "video", "audio", "object", "canvas", "progress", "meter", "rp",
	"svg", "math",
)

// maxColourCandidates caps the list of colours kept for one element.
const maxColourCandidates = 8

// htmlState is what a child inherits from its parent and may change. Whether
// the text of a node is written is decided by shown.
type htmlState struct {
	invisible bool    // visibility:hidden or collapse; a child with visibility:visible shows again
	size      float64 // the computed font size in px
	root      float64 // the font size of the html element, for rem (16 before it)
	zoom      float64 // the product of every zoom and scale above, 1 at the start; no font size undoes it
	opacity   float64 // the product of every opacity above, 1 at the start
	fgs       []rgba  // every text colour the element declares (black at the start): all must pass
	bgs       []rgba  // every background it declares; none when the page background is not known
	fgBad     bool    // a text colour this code cannot read: not shown until a descendant sets readable ones
	bgBad     bool    // the same for the background
}

// rgba is a colour, or "not known" when ok is false.
type rgba struct {
	r, g, b, a float64 // 0 to 1
	ok         bool
}

const (
	minShownSize     = 3.0 // px: a smaller font is not read
	minShownAlpha    = 0.1 // a text colour at or under this is not seen
	minContrastRatio = 1.3 // WCAG: under this the text is lost in its background
	minShownOpacity  = 0.1 // a subtree under this is not seen
)

// shown says whether the text of a node is given: it is drawn at a readable
// size, with a colour that is seen against EVERY background the element
// declares.
func (s htmlState) shown() bool {
	if s.invisible || s.size*s.zoom < minShownSize || s.fgBad || s.bgBad {
		return false
	}
	for _, fg := range s.fgs {
		if !fg.ok {
			continue
		}
		if fg.a <= minShownAlpha {
			return false
		}
		for _, bg := range s.bgs {
			if !bg.ok {
				continue
			}
			mix := rgba{r: fg.r*fg.a + bg.r*(1-fg.a), g: fg.g*fg.a + bg.g*(1-fg.a), b: fg.b*fg.a + bg.b*(1-fg.a), ok: true}
			if contrastRatio(mix, bg) < minContrastRatio {
				return false
			}
		}
	}
	return true
}

func luminance(c rgba) float64 {
	lin := func(v float64) float64 {
		if v <= 0.03928 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.r) + 0.7152*lin(c.g) + 0.0722*lin(c.b)
}

// contrastRatio is the WCAG contrast ratio of two colours, 1 to 21.
func contrastRatio(a, b rgba) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// ---- colours

var cssColorNames = func() map[string]rgba {
	const table = "aliceblue f0f8ff antiquewhite faebd7 aqua 00ffff aquamarine 7fffd4 azure f0ffff beige f5f5dc bisque ffe4c4 black 000000 blanchedalmond ffebcd blue 0000ff blueviolet 8a2be2 brown a52a2a burlywood deb887 cadetblue 5f9ea0 chartreuse 7fff00 chocolate d2691e coral ff7f50 cornflowerblue 6495ed cornsilk fff8dc crimson dc143c cyan 00ffff darkblue 00008b darkcyan 008b8b darkgoldenrod b8860b darkgray a9a9a9 darkgreen 006400 darkgrey a9a9a9 darkkhaki bdb76b darkmagenta 8b008b darkolivegreen 556b2f darkorange ff8c00 darkorchid 9932cc darkred 8b0000 darksalmon e9967a darkseagreen 8fbc8f darkslateblue 483d8b darkslategray 2f4f4f darkslategrey 2f4f4f darkturquoise 00ced1 darkviolet 9400d3 deeppink ff1493 deepskyblue 00bfff dimgray 696969 dimgrey 696969 dodgerblue 1e90ff firebrick b22222 floralwhite fffaf0 forestgreen 228b22 fuchsia ff00ff gainsboro dcdcdc ghostwhite f8f8ff gold ffd700 goldenrod daa520 gray 808080 green 008000 greenyellow adff2f grey 808080 honeydew f0fff0 hotpink ff69b4 indianred cd5c5c indigo 4b0082 ivory fffff0 khaki f0e68c lavender e6e6fa lavenderblush fff0f5 lawngreen 7cfc00 lemonchiffon fffacd lightblue add8e6 lightcoral f08080 lightcyan e0ffff lightgoldenrodyellow fafad2 lightgray d3d3d3 lightgreen 90ee90 lightgrey d3d3d3 lightpink ffb6c1 lightsalmon ffa07a lightseagreen 20b2aa lightskyblue 87cefa lightslategray 778899 lightslategrey 778899 lightsteelblue b0c4de lightyellow ffffe0 lime 00ff00 limegreen 32cd32 linen faf0e6 magenta ff00ff maroon 800000 mediumaquamarine 66cdaa mediumblue 0000cd mediumorchid ba55d3 mediumpurple 9370db mediumseagreen 3cb371 mediumslateblue 7b68ee mediumspringgreen 00fa9a mediumturquoise 48d1cc mediumvioletred c71585 midnightblue 191970 mintcream f5fffa mistyrose ffe4e1 moccasin ffe4b5 navajowhite ffdead navy 000080 oldlace fdf5e6 olive 808000 olivedrab 6b8e23 orange ffa500 orangered ff4500 orchid da70d6 palegoldenrod eee8aa palegreen 98fb98 paleturquoise afeeee palevioletred db7093 papayawhip ffefd5 peachpuff ffdab9 peru cd853f pink ffc0cb plum dda0dd powderblue b0e0e6 purple 800080 rebeccapurple 663399 red ff0000 rosybrown bc8f8f royalblue 4169e1 saddlebrown 8b4513 salmon fa8072 sandybrown f4a460 seagreen 2e8b57 seashell fff5ee sienna a0522d silver c0c0c0 skyblue 87ceeb slateblue 6a5acd slategray 708090 slategrey 708090 snow fffafa springgreen 00ff7f steelblue 4682b4 tan d2b48c teal 008080 thistle d8bfd8 tomato ff6347 turquoise 40e0d0 violet ee82ee wheat f5deb3 white ffffff whitesmoke f5f5f5 yellow ffff00 yellowgreen 9acd32"
	f := strings.Fields(table)
	m := make(map[string]rgba, len(f)/2)
	for i := 0; i+1 < len(f); i += 2 {
		c, _ := parseHexColor(f[i+1])
		m[f[i]] = c
	}
	return m
}()

// parseHexColor reads 3, 4, 6 or 8 hex digits (no #).
func parseHexColor(h string) (rgba, bool) {
	if n := len(h); n != 3 && n != 4 && n != 6 && n != 8 {
		return rgba{}, false
	}
	for _, r := range h {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return rgba{}, false
		}
	}
	if len(h) <= 4 {
		var d []byte
		for i := 0; i < len(h); i++ {
			d = append(d, h[i], h[i])
		}
		h = string(d)
	}
	v := func(i int) float64 {
		n, _ := strconv.ParseUint(h[i:i+2], 16, 8)
		return float64(n) / 255
	}
	c := rgba{r: v(0), g: v(2), b: v(4), a: 1, ok: true}
	if len(h) == 8 {
		c.a = v(6)
	}
	return c, true
}

// parseColor reads a CSS colour: #rgb, #rgba, #rrggbb, #rrggbbaa, rgb() and
// rgba() with commas or spaces, numbers or percentages, hsl() and hsla(),
// transparent and the 148 named colours. legacy also takes hex without # (the
// colour attributes bgcolor, text and <font color>). ok is false for anything
// else: the colour is then "not known".
func parseColor(v string, legacy bool) (rgba, bool) {
	v = lowerASCII(trimCSS(v))
	switch {
	case v == "transparent":
		return rgba{ok: true}, true // black with alpha 0
	case strings.HasPrefix(v, "#"):
		return parseHexColor(v[1:])
	}
	if c, ok := cssColorNames[v]; ok {
		return c, true
	}
	for _, fn := range []string{"rgba", "rgb", "hsla", "hsl"} {
		if !strings.HasPrefix(v, fn+"(") || !strings.HasSuffix(v, ")") {
			continue
		}
		args := strings.NewReplacer(",", " ", "/", " ").Replace(v[len(fn)+1 : len(v)-1])
		f := strings.Fields(args)
		if len(f) != 3 && len(f) != 4 {
			return rgba{}, false
		}
		alpha := 1.0
		if len(f) == 4 {
			a, ok := cssFraction(f[3])
			if !ok {
				return rgba{}, false
			}
			alpha = a
		}
		if strings.HasPrefix(fn, "rgb") {
			var ch [3]float64
			for i := 0; i < 3; i++ {
				if strings.HasSuffix(f[i], "%") {
					p, ok := cssFraction(f[i])
					if !ok {
						return rgba{}, false
					}
					ch[i] = p
					continue
				}
				n, err := strconv.ParseFloat(f[i], 64)
				if err != nil {
					return rgba{}, false
				}
				ch[i] = math.Min(math.Max(n/255, 0), 1)
			}
			return rgba{r: ch[0], g: ch[1], b: ch[2], a: alpha, ok: true}, true
		}
		h, err := strconv.ParseFloat(strings.TrimSuffix(f[0], "deg"), 64)
		s, ok1 := cssFraction(f[1])
		l, ok2 := cssFraction(f[2])
		if err != nil || !ok1 || !ok2 {
			return rgba{}, false
		}
		r, g, b := hslToRGB(h, s, l)
		return rgba{r: r, g: g, b: b, a: alpha, ok: true}, true
	}
	if legacy && (len(v) == 3 || len(v) == 6) {
		return parseHexColor(v) // hex without #: quirks mode, and the colour attributes
	}
	return rgba{}, false
}

type colorKind int

const (
	colEmpty colorKind = iota // no value: no declaration
	colRead                   // a colour this code reads
	colBad                    // not a colour this code reads: the text is not shown (not clear, so not given)
	colLeave                  // inherit, currentcolor and the like: the inherited colour stays
)

// classifyColor says what a colour value is for this code. Hex of 3 or 6
// digits without # is read as that colour (quirks mode, and the colour
// attributes). Anything else that is not a colour this code knows (lab(),
// oklch(), color-mix(), var(), system colours, a word that is no colour) is
// bad.
func classifyColor(v string) (rgba, colorKind) {
	v = strings.ToLower(trimCSS(v))
	switch v {
	case "":
		return rgba{}, colEmpty
	case "inherit", "currentcolor", "initial", "unset", "revert", "revert-layer":
		return rgba{}, colLeave
	}
	if c, ok := parseColor(v, true); ok {
		return c, colRead
	}
	return rgba{}, colBad
}

// cssFraction reads a number or a percentage as a fraction of 1, clamped.
func cssFraction(v string) (float64, bool) {
	n, unit, ok := cssLength(v)
	if !ok {
		return 0, false
	}
	switch unit {
	case "":
	case "%":
		n /= 100
	default:
		return 0, false
	}
	return math.Min(math.Max(n, 0), 1), true
}

func hslToRGB(h, s, l float64) (r, g, b float64) {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	h /= 360
	if s == 0 {
		return l, l, l
	}
	q := l + s - l*s
	if l < 0.5 {
		q = l * (1 + s)
	}
	p := 2*l - q
	hue := func(t float64) float64 {
		if t < 0 {
			t++
		}
		if t > 1 {
			t--
		}
		switch {
		case t < 1.0/6:
			return p + (q-p)*6*t
		case t < 0.5:
			return q
		case t < 2.0/3:
			return p + (q-p)*(2.0/3-t)*6
		}
		return p
	}
	return hue(h + 1.0/3), hue(h), hue(h - 1.0/3)
}

// ---- inline styles, read by CSS syntax

// cssDecl is one declaration of a style attribute.
type cssDecl struct {
	prop, val string // both decoded; the value in lower case, without !important
	broken    bool   // it ran into the end of an unclosed string or bracket
}

// cssStyle holds EVERY declaration of each property, in order: no "last valid
// one wins".
type cssStyle struct{ by map[string][]cssDecl }

func (s cssStyle) all(prop string) []cssDecl { return s.by[prop] }

// anyVal says whether any declaration of prop has one of the values.
func (s cssStyle) anyVal(prop string, vals ...string) bool {
	for _, d := range s.by[prop] {
		for _, v := range vals {
			if d.val == v {
				return true
			}
		}
	}
	return false
}

// CSS white space is space, tab, LF, CR and FF. A no-break space is an
// ordinary character.
func isCSSSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func trimCSS(s string) string { return strings.Trim(s, " \t\n\r\f") }

func cssFields(s string) []string {
	var out []string
	start := -1
	for i := 0; i < len(s); i++ {
		if isCSSSpace(s[i]) {
			if start >= 0 {
				out = append(out, s[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

func lowerASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// stripCSSComments removes /* ... */ outside strings (each becomes one space;
// an unclosed one runs to the end). A string ends at its quote or at a line
// break.
func stripCSSComments(s string) string {
	if !strings.Contains(s, "/*") {
		return s
	}
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			b.WriteByte(c)
			i++
			b.WriteByte(s[i])
		case quote != 0:
			b.WriteByte(c)
			if c == quote || c == '\n' || c == '\r' || c == '\f' {
				quote = 0 // a line break ends a string too (a bad string, as CSS reads it)
			}
		case c == '"' || c == '\'':
			quote = c
			b.WriteByte(c)
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			b.WriteByte(' ')
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += 2 + end + 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type cssRaw struct {
	text   string
	broken bool
}

// splitCSSDecls splits on ";" outside strings and outside ( ), [ ] and { }. An
// unclosed string or bracket runs to the end: what is left is one declaration,
// marked broken. A string that meets a line break ends there (CSS calls it a
// bad string and reads on), so a quote cannot swallow the declarations after it.
func splitCSSDecls(s string) []cssRaw {
	var out []cssRaw
	var quote byte
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			i++ // the next character is escaped
		case quote != 0:
			if c == quote || c == '\n' || c == '\r' || c == '\f' {
				quote = 0 // a line break ends a string too: CSS goes on at the next ";"
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
		case (c == ')' || c == ']' || c == '}') && depth > 0:
			depth--
		case c == ';' && depth == 0:
			out = append(out, cssRaw{text: s[start:i]})
			start = i + 1
		}
	}
	if start <= len(s) && trimCSS(s[min(start, len(s)):]) != "" {
		out = append(out, cssRaw{text: s[start:], broken: quote != 0 || depth > 0})
	}
	return out
}

// cutCSSColon splits a declaration at its first ":" that is not escaped.
func cutCSSColon(s string) (prop, val string, ok bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case ':':
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// decodeCSSEscapes decodes backslash escapes: "\" and 1 to 6 hex digits and at
// most one white space is that code point; "\" and any other character is
// that character.
func decodeCSSEscapes(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			b.WriteRune('�')
			break
		}
		if isHexDigit(s[i]) {
			j := i
			for j < len(s) && j-i < 6 && isHexDigit(s[j]) {
				j++
			}
			n, _ := strconv.ParseUint(s[i:j], 16, 32)
			i = j
			if i < len(s) && isCSSSpace(s[i]) {
				if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
					i++
				}
				i++
			}
			if n == 0 || n > 0x10FFFF || n >= 0xD800 && n <= 0xDFFF {
				n = 0xFFFD
			}
			b.WriteRune(rune(n))
			continue
		}
		if s[i] == '\n' || s[i] == '\r' || s[i] == '\f' {
			i++ // a line continuation
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// cutImportant cuts "!important" (also "! important") off a value.
func cutImportant(v string) string {
	if i := strings.LastIndexByte(v, '!'); i >= 0 && lowerASCII(trimCSS(v[i+1:])) == "important" {
		return trimCSS(v[:i])
	}
	return v
}

func parseStyle(style string) cssStyle {
	st := cssStyle{by: map[string][]cssDecl{}}
	if style == "" {
		return st
	}
	for _, raw := range splitCSSDecls(stripCSSComments(style)) {
		prop, val, ok := cutCSSColon(raw.text)
		if !ok {
			continue
		}
		prop = lowerASCII(trimCSS(decodeCSSEscapes(prop)))
		if prop == "" {
			continue
		}
		val = lowerASCII(cutImportant(trimCSS(decodeCSSEscapes(val))))
		st.by[prop] = append(st.by[prop], cssDecl{prop: prop, val: val, broken: raw.broken})
	}
	return st
}

func setOf(w ...string) map[string]bool {
	m := make(map[string]bool, len(w))
	for _, s := range w {
		m[s] = true
	}
	return m
}

var cssFontWords = map[string]float64{"xx-small": 9, "x-small": 10, "small": 13, "medium": 16, "large": 18, "x-large": 24, "xx-large": 32, "xxx-large": 48}

// cssNumber reads a CSS number from the start of v: an optional sign, digits,
// an optional "." with at least one digit, an optional exponent. "13." is a
// number followed by ".", not a number with a dot.
func cssNumber(v string) (n float64, rest string, ok bool) {
	i := 0
	if i < len(v) && (v[i] == '+' || v[i] == '-') {
		i++
	}
	digits := false
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
		digits = true
	}
	if i+1 < len(v) && v[i] == '.' && v[i+1] >= '0' && v[i+1] <= '9' {
		i++
		for i < len(v) && v[i] >= '0' && v[i] <= '9' {
			i++
		}
		digits = true
	}
	if !digits {
		return 0, "", false
	}
	if i+1 < len(v) && (v[i] == 'e' || v[i] == 'E') && (v[i+1] >= '0' && v[i+1] <= '9' || (v[i+1] == '-' || v[i+1] == '+') && i+2 < len(v) && v[i+2] >= '0' && v[i+2] <= '9') {
		i += 2
		for i < len(v) && v[i] >= '0' && v[i] <= '9' {
			i++
		}
	}
	f, err := strconv.ParseFloat(v[:i], 64)
	if err != nil {
		return 0, "", false
	}
	return f, v[i:], true
}

// cssLength reads a dimension: a number and a unit of letters or %. Nothing
// else may be in it: "13 px" and "13.px" are not lengths.
func cssLength(v string) (num float64, unit string, ok bool) {
	n, rest, ok := cssNumber(v)
	if !ok {
		return 0, "", false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '%') {
			return 0, "", false
		}
	}
	return n, lowerASCII(rest), true
}

// cssUnitPx is how many px one unit is, against a font of size font and a root
// font of size root. Viewport and container units are taken as a 1000 x 800
// screen. A unit not listed is not known.
func cssUnitPx(unit string, font, root float64) (float64, bool) {
	switch unit {
	case "", "px":
		return 1, true
	case "pt":
		return 4.0 / 3, true
	case "pc":
		return 16, true
	case "in":
		return 96, true
	case "cm":
		return 37.8, true
	case "mm":
		return 3.78, true
	case "q":
		return 0.945, true
	case "em":
		return font, true
	case "rem":
		return root, true
	case "ex", "ch":
		return font / 2, true
	case "rex", "rch":
		return root / 2, true
	case "cap":
		return font * 0.7, true
	case "rcap":
		return root * 0.7, true
	case "ic":
		return font, true
	case "ric":
		return root, true
	case "lh":
		return font * 1.2, true
	case "rlh":
		return root * 1.2, true
	case "vw", "vi", "svw", "lvw", "dvw", "svi", "lvi", "dvi", "vmax", "svmax", "lvmax", "dvmax", "cqw", "cqi", "cqmax":
		return 10, true
	case "vh", "vb", "svh", "lvh", "dvh", "svb", "lvb", "dvb", "vmin", "svmin", "lvmin", "dvmin", "cqh", "cqb", "cqmin":
		return 8, true
	}
	return 0, false
}

type lenKind int

const (
	lenOther   lenKind = iota // a keyword, or not a length at all: nothing to read
	lenNum                    // a number with a unit this code knows
	lenUnclear                // a function, a unit not known, or a broken declaration: cannot be worked out
)

type cssLen struct {
	kind lenKind
	n    float64 // the number
	px   float64 // in px (0 for a percentage)
	pct  bool
	zero bool // 0, or 1 px or less and not negative
}

// readLen reads a length declaration. A function (calc, min, max, clamp, var,
// env, attr, ...) is not evaluated: it cannot be worked out. Neither can a
// unit that is not known, nor a broken declaration.
func readLen(d cssDecl, font, root float64) cssLen {
	if d.broken || strings.Contains(d.val, "(") {
		return cssLen{kind: lenUnclear}
	}
	n, unit, ok := cssLength(d.val)
	if !ok {
		return cssLen{}
	}
	if unit == "%" {
		return cssLen{kind: lenNum, n: n, pct: true, zero: n == 0}
	}
	per, known := cssUnitPx(unit, font, root)
	if !known {
		return cssLen{kind: lenUnclear}
	}
	return cssLen{kind: lenNum, n: n, px: n * per, zero: n == 0 || n > 0 && n*per <= 1}
}

// cssFontSizeOf computes one font-size declaration in px, against the
// parent's size and the root's. ok is false for a declaration to ignore. A
// declaration this code cannot work out (a function, a unit not known, a
// broken one) is 0: not clear, so not given.
func cssFontSizeOf(d cssDecl, parent, root float64) (px float64, ok bool) {
	if d.broken || strings.Contains(d.val, "(") {
		return 0, true
	}
	return cssFontSizeValue(d.val, parent, root)
}

func cssFontSizeValue(v string, parent, root float64) (float64, bool) {
	if px, ok := cssFontWords[v]; ok {
		return px, true
	}
	switch v {
	case "smaller":
		return parent * 0.83, true
	case "larger":
		return parent * 1.2, true
	case "inherit", "unset":
		return parent, true
	case "initial":
		return 16, true
	}
	n, unit, isLen := cssLength(v)
	if !isLen || n < 0 {
		return 0, false
	}
	if unit == "%" {
		return n / 100 * parent, true
	}
	per, known := cssUnitPx(unit, parent, root)
	if !known {
		return 0, true
	}
	return n * per, true // a bare number counts as px (quirks mode); 0 is 0
}

// cssFontShorthandOf finds the size in a font shorthand: the first space-
// separated token whose part before "/" reads as a size. A bare number other
// than 0 is a weight, not a size.
func cssFontShorthandOf(d cssDecl, parent, root float64) (float64, bool) {
	if d.broken {
		return 0, true
	}
	for _, tok := range splitOutsideParens(d.val) {
		size, _, _ := strings.Cut(tok, "/")
		if strings.Contains(tok, "(") {
			return 0, true // cannot be worked out
		}
		if n, unit, isLen := cssLength(size); isLen && unit == "" && n != 0 {
			continue // a weight
		}
		if px, ok := cssFontSizeValue(size, parent, root); ok && size != "inherit" && size != "unset" && size != "initial" {
			return px, true
		}
	}
	return 0, false
}

// splitOutsideParens splits on CSS white space, keeping rgb(0 0 0) together.
func splitOutsideParens(v string) []string {
	var out []string
	depth, start := 0, -1
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		}
		if isCSSSpace(c) && depth == 0 {
			if start >= 0 {
				out = append(out, v[start:i])
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		out = append(out, v[start:])
	}
	return out
}

type cssFunc struct {
	name string
	args []string
}

// cssFuncs reads a value made of functions, "rotate(3deg) scale(.4, 2)". ok is
// false when it holds anything else.
func cssFuncs(v string) ([]cssFunc, bool) {
	var out []cssFunc
	i := 0
	for {
		for i < len(v) && isCSSSpace(v[i]) {
			i++
		}
		if i >= len(v) {
			return out, true
		}
		j := i
		for j < len(v) && (v[j] >= 'a' && v[j] <= 'z' || v[j] >= '0' && v[j] <= '9' || v[j] == '-' || v[j] == '_') {
			j++
		}
		if j == i || j >= len(v) || v[j] != '(' {
			return nil, false
		}
		name := v[i:j]
		depth, k := 0, j
		var quote byte
		var args []string
		argStart := j + 1
		for ; k < len(v); k++ {
			c := v[k]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				continue
			}
			switch c {
			case '"', '\'':
				quote = c
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 1 {
					args = append(args, trimCSS(v[argStart:k]))
					argStart = k + 1
				}
			}
			if depth == 0 {
				break
			}
		}
		if depth != 0 {
			return nil, false
		}
		args = append(args, trimCSS(v[argStart:k]))
		out = append(out, cssFunc{name: name, args: args})
		i = k + 1
	}
}

// cssClipsAxis says whether any overflow declaration clips the axis ("x" or
// "y") with hidden or clip.
func cssClipsAxis(d cssStyle, axis string) bool {
	for _, dc := range d.all("overflow") {
		f := cssFields(dc.val)
		if len(f) == 0 {
			continue
		}
		pick := f[0] // the x axis, or the only value
		if axis == "y" && len(f) > 1 {
			pick = f[1]
		}
		if pick == "hidden" || pick == "clip" {
			return true
		}
	}
	return d.anyVal("overflow-"+axis, "hidden", "clip")
}

// cssBoxHidden says whether the element is a box of 1 px or less (or one this
// code cannot work out) that clips what is in it: height, max-height, width and
// max-width, and the width and height attributes. Without overflow hidden or
// clip on the axis the content overflows and is seen.
func cssBoxHidden(d cssStyle, attrs map[string]string, font, root float64) bool {
	for _, p := range []struct{ prop, attr, axis string }{{"height", "height", "y"}, {"max-height", "", "y"}, {"width", "width", "x"}, {"max-width", "", "x"}} {
		candidate := false
		for _, dc := range d.all(p.prop) {
			l := readLen(dc, font, root)
			if l.kind == lenUnclear || l.kind == lenNum && l.zero && l.n >= 0 {
				candidate = true
			}
		}
		if p.attr != "" {
			if a := trimCSS(attrs[p.attr]); a == "0" || a == "1" {
				candidate = true
			}
		}
		if candidate && cssClipsAxis(d, p.axis) {
			return true
		}
	}
	return false
}

// cssMovedAway says whether text is pushed out of sight: text-indent, margin-left
// and margin-top of -500 px or less; with position:absolute or fixed also left
// and top of -500 px or less and right and bottom of 3000 px or more. A
// declaration that cannot be worked out counts.
func cssMovedAway(d cssStyle, font, root float64) bool {
	abs := d.anyVal("position", "absolute", "fixed")
	check := func(prop string, limit float64) bool {
		for _, dc := range d.all(prop) {
			l := readLen(dc, font, root)
			switch {
			case l.kind == lenUnclear:
				return true
			case l.kind == lenNum && !l.pct && (limit < 0 && l.px <= limit || limit > 0 && l.px >= limit):
				return true
			}
		}
		return false
	}
	if check("text-indent", -500) || check("margin-left", -500) || check("margin-top", -500) {
		return true
	}
	return abs && (check("left", -500) || check("top", -500) || check("right", 3000) || check("bottom", 3000))
}

// cssScaleFirst reads the first number of a scale: a number or a percentage.
// ok is false when it cannot be worked out.
func cssScaleFirst(v string) (f float64, ok bool) {
	n, unit, isLen := cssLength(trimCSS(v))
	if !isLen || (unit != "" && unit != "%") {
		return 0, false
	}
	if unit == "%" {
		n /= 100
	}
	return math.Abs(n), true
}

// cssTransforms looks at transform, scale, clip and clip-path. gone is true for
// anything that can turn text edge-on, shrink it to nothing, move it away or
// cut it off, or that cannot be worked out. factor is the worst scale: it
// multiplies the zoom product.
func cssTransforms(d cssStyle, font, root float64) (gone bool, factor float64) {
	factor = 1
	for _, dc := range d.all("transform") {
		if dc.broken {
			return true, 0
		}
		if dc.val == "none" {
			continue
		}
		fs, ok := cssFuncs(dc.val)
		if !ok {
			continue // not a transform: invalid, ignored
		}
		f := 1.0
		for _, fn := range fs {
			switch fn.name {
			case "rotate":
			case "translate", "translatex", "translatey", "translatez", "translate3d":
				for _, a := range fn.args {
					l := readLen(cssDecl{val: a}, font, root)
					if l.kind == lenUnclear || l.kind == lenNum && !l.pct && (l.px <= -500 || l.px >= 3000) {
						return true, 0
					}
				}
			case "scale", "scalex", "scaley", "scale3d":
				n, ok := cssScaleFirst(fn.args[0])
				if !ok || n < 0.2 {
					return true, 0
				}
				f *= n
			default:
				return true, 0 // matrix, rotatex, skew, perspective...: not followed
			}
		}
		factor = math.Min(factor, f)
	}
	sf := 1.0
	for _, dc := range d.all("scale") {
		if dc.broken || strings.Contains(dc.val, "(") {
			return true, 0
		}
		if dc.val == "none" {
			continue
		}
		fields := cssFields(dc.val)
		if len(fields) == 0 {
			continue
		}
		if n, ok := cssScaleFirst(fields[0]); ok {
			if n < 0.2 {
				return true, 0
			}
			sf = math.Min(sf, n)
		}
	}
	factor *= sf
	abs := d.anyVal("position", "absolute", "fixed")
	for _, dc := range d.all("clip") {
		if dc.broken {
			return true, 0
		}
		if !strings.Contains(dc.val, "(") {
			continue
		}
		fs, ok := cssFuncs(dc.val)
		if !ok {
			return true, 0
		}
		for _, fn := range fs {
			if fn.name != "rect" {
				return true, 0
			}
			vals := fn.args
			if len(vals) == 1 {
				vals = cssFields(fn.args[0])
			}
			for _, v := range vals {
				if strings.Contains(v, "(") {
					return true, 0
				}
			}
			if abs && len(vals) == 4 && vals[0] == vals[1] && vals[1] == vals[2] && vals[2] == vals[3] {
				if _, _, isLen := cssLength(vals[0]); isLen {
					return true, 0
				}
			}
		}
	}
	for _, dc := range d.all("clip-path") {
		if dc.broken {
			return true, 0
		}
		if !strings.Contains(dc.val, "(") {
			continue
		}
		fs, ok := cssFuncs(dc.val)
		if !ok {
			return true, 0
		}
		for _, fn := range fs {
			switch fn.name {
			case "inset":
				first := cssFields(fn.args[0])
				if len(first) == 0 {
					continue
				}
				l := readLen(cssDecl{val: first[0]}, font, root)
				if l.kind == lenUnclear || l.kind == lenNum && l.pct && l.n >= 50 {
					return true, 0
				}
			case "circle":
				first := cssFields(fn.args[0])
				if len(first) == 0 {
					continue
				}
				l := readLen(cssDecl{val: first[0]}, font, root)
				if l.kind == lenUnclear || l.kind == lenNum && l.zero {
					return true, 0
				}
			default:
				return true, 0 // polygon, path, url, ...: not followed
			}
		}
	}
	return false, factor
}

// cssOpacity is the worst opacity among the opacity declarations and the
// filter:opacity() calls of the style. gone is true for one that cannot be
// worked out.
func cssOpacity(d cssStyle) (factor float64, gone bool) {
	prop, filter := 1.0, 1.0
	for _, dc := range d.all("opacity") {
		if dc.broken || strings.Contains(dc.val, "(") {
			return 0, true
		}
		if f, ok := cssFraction(dc.val); ok {
			prop = math.Min(prop, f)
		} else if _, _, isLen := cssLength(dc.val); isLen {
			return 0, true // a unit this code does not know
		}
	}
	for _, dc := range d.all("filter") {
		if !strings.Contains(dc.val, "opacity") {
			continue
		}
		if dc.broken {
			return 0, true
		}
		fs, ok := cssFuncs(dc.val)
		if !ok {
			continue
		}
		for _, fn := range fs {
			if fn.name != "opacity" {
				continue
			}
			f, ok := cssFraction(fn.args[0])
			if !ok {
				return 0, true
			}
			filter = math.Min(filter, f)
		}
	}
	return prop * filter, false
}

var cssUnresolvedPrefixes = []string{"lab(", "lch(", "oklab(", "oklch(", "color(", "color-mix(", "light-dark(", "hwb(", "var(", "env(", "attr(", "-webkit-", "-apple-"}

var cssSystemColors = setOf("canvas", "canvastext", "linktext", "visitedtext", "activetext", "buttonface", "buttontext", "buttonborder", "field", "fieldtext", "highlight", "highlighttext", "selecteditem", "selecteditemtext", "mark", "marktext", "graytext", "accentcolor", "accentcolortext")

// htmlChildState works out what an element does to the state it inherits. gone
// is true when its whole subtree is dropped for good, whatever a child says.
func htmlChildState(n *html.Node, st htmlState) (out htmlState, gone bool) {
	out = st
	// HTML keeps the FIRST of a repeated attribute.
	attrs := map[string]string{}
	for _, a := range n.Attr {
		k := lowerASCII(a.Key)
		if _, dup := attrs[k]; !dup {
			attrs[k] = a.Val
		}
	}
	if _, ok := attrs["hidden"]; ok {
		return out, true
	}
	d := parseStyle(attrs["style"])

	if d.anyVal("display", "none") || cssContentHidden(d) {
		return out, true
	}
	if cssBoxHidden(d, attrs, st.size, st.root) || cssMovedAway(d, st.size, st.root) {
		return out, true
	}
	tGone, scale := cssTransforms(d, st.size, st.root)
	if tGone {
		return out, true
	}
	// Opacity multiplies down the tree; a child cannot raise it.
	op, opGone := cssOpacity(d)
	if opGone {
		return out, true
	}
	out.opacity *= op
	if out.opacity < minShownOpacity {
		return out, true
	}
	// Visibility: any hidden or collapse hides; visible shows again only when
	// EVERY visibility declaration says visible.
	if vis := d.all("visibility"); len(vis) > 0 {
		allVisible := true
		for _, dc := range vis {
			switch dc.val {
			case "hidden", "collapse":
				out.invisible = true
				allVisible = false
			case "visible":
			default:
				allVisible = false
			}
		}
		if allVisible {
			out.invisible = false
		}
	}
	// The font size: some elements shrink by themselves, then the declarations
	// say, and the smallest computed one counts.
	switch n.Data {
	case "small", "sub", "sup", "h5":
		out.size *= 0.83
	case "h6":
		out.size *= 0.67
	}
	smallest, have := 0.0, false
	for _, dc := range d.all("font-size") {
		if px, ok := cssFontSizeOf(dc, st.size, st.root); ok {
			if !have || px < smallest {
				smallest, have = px, true
			}
		}
	}
	for _, dc := range d.all("font") {
		if px, ok := cssFontShorthandOf(dc, st.size, st.root); ok {
			if !have || px < smallest {
				smallest, have = px, true
			}
		}
	}
	if have {
		out.size = smallest
	}
	if n.Data == "html" {
		out.root = out.size
	}
	// Zoom and scale are their own product: no font size below undoes them.
	out.zoom *= scale
	zoom, haveZoom := 0.0, false
	for _, dc := range d.all("zoom") {
		var z float64
		switch {
		case dc.broken || strings.Contains(dc.val, "("):
			z = 0
		case dc.val == "normal":
			z = 1
		default:
			num, unit, ok := cssLength(dc.val)
			switch {
			case !ok:
				continue
			case unit == "%":
				z = num / 100
			case unit == "":
				z = num
			default:
				z = 0 // a unit this code does not know
			}
		}
		if !haveZoom || z < zoom {
			zoom, haveZoom = z, true
		}
	}
	if haveZoom {
		out.zoom *= zoom
	}

	// Text colour: every declared colour is a candidate and all must pass; one
	// this code cannot read means the text is not shown until a descendant sets
	// readable ones.
	var fgs []rgba
	fgBad := false
	addFg := func(v string) {
		switch c, kind := classifyColor(v); kind {
		case colRead:
			fgs = append(fgs, c)
		case colBad:
			fgBad = true
		}
	}
	if n.Data == "font" {
		addFg(attrs["color"])
	}
	if n.Data == "body" {
		addFg(attrs["text"])
	}
	for _, p := range []string{"color", "-webkit-text-fill-color"} {
		for _, dc := range d.all(p) {
			if dc.broken {
				fgBad = true
				continue
			}
			addFg(dc.val)
		}
	}
	if len(fgs) > 0 || fgBad {
		if len(fgs) > 0 {
			out.fgs = capColours(fgs)
		}
		out.fgBad = fgBad
	}
	// Background: every declared plain colour is a candidate (a picture or a
	// gradient is not one: it may not load). Alpha 0 is no candidate, a
	// translucent colour is blended over what was behind, when that is known.
	var bgs []rgba
	bgBad := false
	addBg := func(c rgba) {
		switch {
		case c.a == 0:
		case c.a >= 1:
			bgs = append(bgs, c)
		default:
			for _, in := range st.bgs {
				if in.ok {
					bgs = append(bgs, rgba{r: c.r*c.a + in.r*(1-c.a), g: c.g*c.a + in.g*(1-c.a), b: c.b*c.a + in.b*(1-c.a), a: 1, ok: true})
				}
			}
		}
	}
	addBgValue := func(v string) {
		switch c, kind := classifyColor(v); kind {
		case colRead:
			addBg(c)
		case colBad:
			bgBad = true
		}
	}
	addBgValue(attrs["bgcolor"])
	for _, dc := range d.all("background-color") {
		if dc.broken {
			bgBad = true
			continue
		}
		addBgValue(dc.val)
	}
	for _, dc := range d.all("background") {
		if dc.broken {
			continue
		}
		for _, tok := range splitOutsideParens(dc.val) {
			if strings.Contains(tok, "url(") || strings.Contains(tok, "gradient(") || strings.Contains(tok, "image-set(") || strings.Contains(tok, "image(") || strings.Contains(tok, "element(") {
				continue
			}
			c, kind := classifyColor(tok)
			switch {
			case kind == colRead:
				addBg(c)
			case kind == colBad && cssIsUnresolvedColour(tok):
				bgBad = true
			}
		}
	}
	if len(bgs) > 0 || bgBad {
		if len(bgs) > 0 {
			out.bgs = capColours(bgs)
		}
		out.bgBad = bgBad
	}
	return out, false
}

func capColours(c []rgba) []rgba {
	if len(c) > maxColourCandidates {
		return c[:maxColourCandidates]
	}
	return c
}

// cssIsUnresolvedColour says whether a token of the background shorthand is a
// real colour this code cannot work out (not just any word of the shorthand).
func cssIsUnresolvedColour(tok string) bool {
	if cssSystemColors[tok] {
		return true
	}
	for _, p := range cssUnresolvedPrefixes {
		if strings.HasPrefix(tok, p) {
			return true
		}
	}
	return false
}

// cssContentHidden says whether content-visibility hides the element, or says
// something that cannot be worked out.
func cssContentHidden(d cssStyle) bool {
	for _, dc := range d.all("content-visibility") {
		if dc.val == "hidden" || dc.broken || strings.Contains(dc.val, "(") {
			return true
		}
	}
	return false
}

// shownLink is the address of an http, https or mailto link, cleaned and cut
// at maxLinkRunes, or "" for any other.
func shownLink(href string) string {
	href = strings.TrimSpace(href)
	l := strings.ToLower(href)
	if !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "https://") && !strings.HasPrefix(l, "mailto:") {
		return ""
	}
	return strings.ReplaceAll(cleanText(href, maxLinkRunes, false), " ", "%20")
}

// holdsAddress says whether the link's text already holds its address, with
// or without the scheme.
func holdsAddress(text, addr string) bool {
	t, a := strings.ToLower(text), strings.ToLower(addr)
	if strings.Contains(t, a) {
		return true
	}
	for _, scheme := range []string{"https://", "http://", "mailto:"} {
		if strings.HasPrefix(a, scheme) {
			a = strings.TrimSuffix(strings.TrimPrefix(a, scheme), "/")
			break
		}
	}
	return a != "" && strings.Contains(t, a)
}

// htmlWriter walks the parsed tree and writes what the person sees.
type htmlWriter struct {
	b       strings.Builder
	tooDeep bool
	images  int // images drawn so far: a link around one shows something
}

func (w *htmlWriter) breakTo(n int) { // end the line (n=1) or leave a blank line (n=2)
	s := w.b.String()
	if s == "" {
		return
	}
	have := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\n' && have < n; i-- {
		have++
	}
	for ; have < n; have++ {
		w.b.WriteByte('\n')
	}
}

func (w *htmlWriter) text(t string, pre bool) {
	if pre {
		w.b.WriteString(t)
		return
	}
	// Collapse runs of white space to one space, none at a line start.
	cur := w.b.String()
	space := cur == "" || cur[len(cur)-1] == ' ' || cur[len(cur)-1] == '\n'
	for _, r := range t {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !space {
				w.b.WriteByte(' ')
				space = true
			}
			continue
		}
		w.b.WriteRune(r)
		space = false
	}
}

// imageIsDot says whether an image is a point: a width or height of 0 or 1 in
// its attributes (the first of a repeated one) or 1 px or less in its style.
func imageIsDot(n *html.Node) bool {
	attrs := map[string]string{}
	for _, a := range n.Attr {
		k := lowerASCII(a.Key)
		if _, dup := attrs[k]; !dup {
			attrs[k] = a.Val
		}
	}
	for _, p := range []string{"width", "height"} {
		if v := trimCSS(attrs[p]); v == "0" || v == "1" {
			return true
		}
	}
	d := parseStyle(attrs["style"])
	for _, p := range []string{"width", "height", "max-width", "max-height"} {
		for _, dc := range d.all(p) {
			if l := readLen(dc, 16, 16); l.kind == lenNum && l.zero && l.n >= 0 {
				return true
			}
		}
	}
	return false
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

func (w *htmlWriter) walk(n *html.Node, st htmlState, pre bool, depth int) {
	switch n.Type {
	case html.TextNode:
		if st.shown() {
			w.text(n.Data, pre)
		}
		return
	case html.ElementNode:
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.walk(c, st, pre, depth+1)
		}
		return
	default:
		return // comments (conditional comments too) and the doctype
	}
	if depth > maxHTMLDepth {
		w.tooDeep = true
		return
	}
	name := n.Data
	if htmlGoneTags[name] || name == "dialog" && !hasAttr(n, "open") {
		return
	}
	st, gone := htmlChildState(n, st)
	if gone {
		return
	}
	if name == "pre" {
		pre = true
	}
	block := htmlBlocks[name]
	if block > 0 {
		w.breakTo(block)
	} else if name == "td" || name == "th" {
		if s := w.b.String(); s != "" && s[len(s)-1] != ' ' && s[len(s)-1] != '\n' {
			w.b.WriteByte(' ')
		}
	}
	from, imagesBefore := w.b.Len(), w.images
	if name == "img" && !st.invisible && !imageIsDot(n) {
		w.images++
	}
	if name == "details" && !hasAttr(n, "open") {
		// Closed: only its first summary is drawn.
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "summary" {
				w.walk(c, st, pre, depth+1)
				break
			}
		}
	} else {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.walk(c, st, pre, depth+1)
		}
	}
	if name == "a" && st.shown() {
		for _, a := range n.Attr {
			if strings.ToLower(a.Key) != "href" {
				continue
			}
			if addr := shownLink(a.Val); addr != "" {
				text := strings.TrimSpace(w.b.String()[from:])
				// A link that shows nothing (no text, no picture) writes nothing:
				// its address could be anything the sender chose.
				if (text != "" || w.images > imagesBefore) && !holdsAddress(text, addr) {
					if text != "" {
						w.b.WriteByte(' ')
					}
					w.b.WriteString("(" + addr + ")")
				}
			}
			break
		}
	}
	if block > 0 {
		w.breakTo(block)
	}
}

// hasStylesheet says whether the HTML has a <style> element or a
// <link rel="stylesheet"> anywhere. A sheet can paint any background, and this
// code does not read sheets.
func hasStylesheet(doc *html.Node) bool {
	stack := []*html.Node{doc}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.Type == html.ElementNode {
			if n.Data == "style" {
				return true
			}
			if n.Data == "link" {
				for _, a := range n.Attr {
					if strings.EqualFold(a.Key, "rel") && strings.Contains(strings.ToLower(a.Val), "stylesheet") {
						return true
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			stack = append(stack, c)
		}
	}
	return false
}

// htmlToText gives the visible text of an HTML part: tags dropped, entities
// decoded, blocks on their own lines, white space collapsed as a browser does
// outside <pre>. It is a reading aid, not a renderer, and the text of an email
// is untrusted whatever this filter does.
//
// The principle: the threat is an instruction the person cannot see, so when
// it is not clear whether Mail shows a text, the text is not given.
//
// The HTML is parsed by the HTML5 tree builder (golang.org/x/net/html, scripting
// off as in Mail, so <noscript> is real markup), which does what a browser does
// with a second <body>, a missing </head>, an end tag it ignores and text in a
// table. The tree is then walked with an inherited state:
//   - gone for good, with everything inside, whatever a child says: the
//     elements in htmlGoneTags, a dialog or details that is not open (a closed
//     details gives its first summary); the hidden attribute; display:none and
//     content-visibility:hidden; a box of 1 px or less with overflow hidden or
//     clip; text moved out of sight (text-indent, margins, offsets, transform,
//     scale, clip-path, clip); an opacity product under 0.1;
//   - not shown until a child says otherwise: visibility:hidden, a font under
//     3 px (computed from absolute sizes, keywords, em, %, the font shorthand,
//     zoom and the elements that shrink), text of a colour with alpha of 0.1 or
//     less, and text whose colour has a WCAG contrast under 1.3 with the
//     background behind it, when both are known.
//
// mso-hide is not a rule: only Outlook knows it, and Apple Mail shows the text.
// aria-hidden is not a reason to drop text: it hides it from screen readers,
// not from the screen. A link with an http, https or mailto address is written
// "text (address)" unless the text already holds the address. Markup nested
// deeper than the parser or this walk allows is ErrSourceUnsupported.
func htmlToText(src string) (string, error) {
	doc, err := html.ParseWithOptions(strings.NewReader(src), html.ParseOptionEnableScripting(false))
	if err != nil {
		return "", unsupported("the HTML could not be read")
	}
	st := htmlState{size: 16, root: 16, zoom: 1, opacity: 1, fgs: []rgba{{a: 1, ok: true}}}
	if !hasStylesheet(doc) {
		st.bgs = []rgba{{r: 1, g: 1, b: 1, a: 1, ok: true}} // no sheet: the page is white
	}
	var w htmlWriter
	w.walk(doc, st, false, 0)
	if w.tooDeep {
		return "", unsupported("the HTML is nested more than %d levels", maxHTMLDepth)
	}
	return tidyHTMLText(w.b.String()), nil
}

// tidyHTMLText trims the ends of lines, caps runs of blank lines at one, and
// trims the whole.
func tidyHTMLText(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			if blank++; blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

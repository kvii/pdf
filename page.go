// Copyright 2014 The Go Authors.  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pdf

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// A Page represent a single page in a PDF file.
// The methods interpret a Page dictionary stored in V.
type Page struct {
	V Value
}

// Page returns the page for the given page number.
// Page numbers are indexed starting at 1, not 0.
// If the page is not found, Page returns a Page with p.V.IsNull().
func (r *Reader) Page(num int) Page {
	num-- // now 0-indexed
	page := r.Trailer().Key("Root").Key("Pages")
Search:
	for page.Key("Type").Name() == "Pages" {
		count := int(page.Key("Count").Int64())
		if count < num {
			return Page{}
		}
		kids := page.Key("Kids")
		for i := 0; i < kids.Len(); i++ {
			kid := kids.Index(i)
			if kid.Key("Type").Name() == "Pages" {
				c := int(kid.Key("Count").Int64())
				if num < c {
					page = kid
					continue Search
				}
				num -= c
				continue
			}
			if kid.Key("Type").Name() == "Page" {
				if num == 0 {
					return Page{kid}
				}
				num--
			}
		}
		break
	}
	return Page{}
}

// NumPage returns the number of pages in the PDF file.
func (r *Reader) NumPage() int {
	return int(r.Trailer().Key("Root").Key("Pages").Key("Count").Int64())
}

// GetPlainText returns all the text in the PDF file
func (r *Reader) GetPlainText() (reader io.Reader, err error) {
	pages := r.NumPage()
	var buf bytes.Buffer
	for i := 1; i <= pages; i++ {
		p := r.Page(i)
		text, err := p.GetPlainText()
		if err != nil {
			return &bytes.Buffer{}, err
		}
		buf.WriteString(text)
	}
	return &buf, nil
}

func (p Page) findInherited(key string) Value {
	for v := p.V; !v.IsNull(); v = v.Key("Parent") {
		if r := v.Key(key); !r.IsNull() {
			return r
		}
	}
	return Value{}
}

/*
func (p Page) MediaBox() Value {
	return p.findInherited("MediaBox")
}

func (p Page) CropBox() Value {
	return p.findInherited("CropBox")
}
*/

// Resources returns the resources dictionary associated with the page.
func (p Page) Resources() Value {
	return p.findInherited("Resources")
}

// XObjects returns a list of the XObjects associated with the page.
func (p Page) XObjects() []string {
	return p.Resources().Key("XObject").Keys()
}

// Fonts returns a list of the fonts associated with the page.
func (p Page) Fonts() []string {
	return p.Resources().Key("Font").Keys()
}

// XObject returns the XObject with the given name associated with the page.
func (p Page) XObject(name string) XObject {
	return XObject{p.Resources().Key("XObject").Key(name)}
}

// Font returns the font with the given name associated with the page.
func (p Page) Font(name string) Font {
	return Font{p.Resources().Key("Font").Key(name), nil, nil}
}

// A XObject represent a xobject in a PDF file.
// The methods interpret a XObject dictionary stored in V.
type XObject struct {
	V Value
}

// Subtype returns the XObject's subtype.
func (x XObject) Subtype() string {
	return x.V.Key("Subtype").Name()
}

// Resources returns the resources dictionary associated with the object.
func (x XObject) Resources() Value {
	return x.V.Key("Resources")
}

// XObjects returns a list of the XObjects associated with the object.
func (x XObject) XObjects() []string {
	return x.Resources().Key("XObject").Keys()
}

// Fonts returns a list of the fonts associated with the object.
func (x XObject) Fonts() []string {
	return x.Resources().Key("Font").Keys()
}

// XObject returns the XObject with the given name associated with the object.
func (x XObject) XObject(name string) XObject {
	return XObject{x.Resources().Key("XObject").Key(name)}
}

// Font returns the font with the given name associated with the object.
func (x XObject) Font(name string) Font {
	return Font{x.Resources().Key("Font").Key(name), nil, nil}
}

// GetPlainText returns the XObject's all text without format.
func (x XObject) GetPlainText() (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = errors.New(fmt.Sprint(r))
		}
	}()
	result = x.getPlainText(map[objptr]struct{}{})
	return
}

func (x XObject) getPlainText(st map[objptr]struct{}) (result string) {
	// Handle in case the is not a form xobject
	if x.V.IsNull() || x.Subtype() != "Form" {
		return ""
	}
	// detect ring
	if _, ok := st[x.V.ptr]; ok {
		panic("detected ring in XObject")
	}
	st[x.V.ptr] = struct{}{}

	fonts := make(map[string]Font)
	for _, font := range x.Fonts() {
		f := x.Font(font)
		fonts[font] = f
	}

	result = getPlainText(x.V, fonts, func(name string) string {
		return x.XObject(name).getPlainText(st)
	})
	delete(st, x.V.ptr)
	return
}

// content returns the XObject's content.
func (x XObject) content(prefix string, g gstate, st map[objptr]struct{}) Content {
	if x.V.IsNull() || x.Subtype() != "Form" {
		return Content{}
	}
	// detect ring
	if _, ok := st[x.V.ptr]; ok {
		panic(errors.New("detected ring in XObject"))
	}
	st[x.V.ptr] = struct{}{}

	fonts := make(map[string]Font)
	for _, font := range x.Fonts() {
		f := x.Font(font)
		fonts[font] = f
	}

	if mv := x.V.Key("Matrix"); mv.Len() == 6 {
		var m matrix
		for i := 0; i < 6; i++ {
			m[i/2][i%2] = mv.Index(i).Float64()
		}
		m[2][2] = 1
		g.CTM = m.mul(g.CTM)
	}

	content := parseContent(container{
		prefix:  prefix,
		v:       x.V,
		g:       g,
		fonts:   fonts,
		st:      st,
		xObject: x.XObject,
	})

	delete(st, x.V.ptr)
	return content
}

// A Font represent a font in a PDF file.
// The methods interpret a Font dictionary stored in V.
type Font struct {
	V       Value
	enc     TextEncoding
	metrics *fontMetrics
}

// BaseFont returns the font's name (BaseFont property).
func (f Font) BaseFont() string {
	return f.V.Key("BaseFont").Name()
}

// FirstChar returns the code point of the first character in the font.
func (f Font) FirstChar() int {
	return int(f.V.Key("FirstChar").Int64())
}

// LastChar returns the code point of the last character in the font.
func (f Font) LastChar() int {
	return int(f.V.Key("LastChar").Int64())
}

// Widths returns the widths of the glyphs in the font.
// In a well-formed PDF, len(f.Widths()) == f.LastChar()+1 - f.FirstChar().
func (f Font) Widths() []float64 {
	x := f.V.Key("Widths")
	var out []float64
	for i := 0; i < x.Len(); i++ {
		out = append(out, x.Index(i).Float64())
	}
	return out
}

func (f Font) loadMetrics() *fontMetrics {
	switch t := f.V.Key("Subtype").Name(); t {
	case "Type1", "MMType1", "TrueType":
		// TODO: Standard 14 fonts have built-in metrics.
		fd := f.V.Key("FontDescriptor")
		if fd.IsNull() {
			return &fontMetrics{scale: 1, defaultWidth: 1}
		}
		return &fontMetrics{
			scale:        0.001,
			defaultWidth: fd.Key("MissingWidth").Float64(),
			ranges: []fontRange{
				makeWidthsRange(f.V.Key("FirstChar"), f.V.Key("Widths")),
			},
		}

	case "Type3":
		return &fontMetrics{
			scale:        f.V.Key("FontMatrix").Index(0).Float64(),
			defaultWidth: 0,
			ranges: []fontRange{
				makeWidthsRange(f.V.Key("FirstChar"), f.V.Key("Widths")),
			},
		}

	case "Type0":
		// TODO: Support /DW2 and /W2 for vertical writing fonts.
		var m fontMetrics
		m.scale = 0.001
		df := f.V.Key("DescendantFonts").Index(0)
		if dw := df.Key("DW"); dw.IsNull() {
			m.defaultWidth = 1000
		} else {
			m.defaultWidth = dw.Float64()
		}

		w := df.Key("W")
		for i := 0; i < w.Len(); {
			// c [w1, w2, ... wn]
			if i+1 < w.Len() && w.Index(i+1).Kind() == Array {
				rg := makeWidthsRange(w.Index(i), w.Index(i+1))
				m.ranges = append(m.ranges, rg)
				i += 2
				continue
			}
			// c-first c-last w
			if i+2 < w.Len() {
				rg := makeWidthRange(w.Index(i), w.Index(i+1), w.Index(i+2))
				m.ranges = append(m.ranges, rg)
				i += 3
				continue
			}
			break
		}
		slices.SortStableFunc(m.ranges, func(a, b fontRange) int {
			if v := cmp.Compare(a.first, b.first); v != 0 {
				return v
			}
			return cmp.Compare(a.last, b.last)
		})

		return &m

	default:
		if DebugOn {
			println("Unknown font subtype:", t)
		}
		return &fontMetrics{scale: 1, defaultWidth: 1}
	}
}

type fontMetrics struct {
	scale        float64
	defaultWidth float64
	ranges       []fontRange
}

func (m fontMetrics) width(code int) float64 {
	i, ok := slices.BinarySearchFunc(m.ranges, code, func(r fontRange, code int) int {
		if code < r.first {
			return 1
		}
		if code > r.last {
			return -1
		}
		return 0
	})
	if !ok {
		return m.defaultWidth * m.scale
	}
	r := m.ranges[i]
	if r.widths != nil {
		return r.widths[code-r.first] * m.scale
	}
	return r.width * m.scale
}

func makeWidthsRange(first, widths Value) (r fontRange) {
	r.first = int(first.Int64())
	r.last = r.first + widths.Len() - 1
	r.widths = make([]float64, widths.Len())
	for i := 0; i < widths.Len(); i++ {
		r.widths[i] = widths.Index(i).Float64()
	}
	return
}

func makeWidthRange(first, last, width Value) (r fontRange) {
	r.first = int(first.Int64())
	r.last = int(last.Int64())
	r.width = width.Float64()
	return
}

type fontRange struct {
	first  int
	last   int
	width  float64
	widths []float64
}

// Width returns the width of the given code point.
func (f Font) Width(code int) float64 {
	if f.metrics == nil {
		f.metrics = f.loadMetrics()
	}
	return f.metrics.width(code)
}

// Encoder returns the encoding between font code point sequences and UTF-8.
//
// The receiver is a pointer so the parsed encoding is cached on the Font;
// with a value receiver the assignment to f.enc would be discarded with the
// copy, defeating the caching entirely.
func (f *Font) Encoder() TextEncoding {
	if f.enc == nil { // caching the Encoder so we don't have to continually parse charmap
		f.enc = f.getEncoder()
	}
	return f.enc
}

func (f Font) getEncoder() TextEncoding {
	toUnicode := f.V.Key("ToUnicode")
	if toUnicode.Kind() == Stream {
		m := readCmap(toUnicode)
		if m != nil && len(m.bfchar) == 0 && len(m.bfrange) == 0 {
			return &ucs2Encoder{}
		}
		if m != nil {
			return m
		}
	}

	enc := f.V.Key("Encoding")
	switch enc.Kind() {
	case Name:
		switch enc.Name() {
		case "WinAnsiEncoding":
			return &byteEncoder{&winAnsiEncoding}
		case "MacRomanEncoding":
			return &byteEncoder{&macRomanEncoding}
		case "Identity-H":
			return &byteEncoder{&pdfDocEncoding}
		case "UniGB-UCS2-H":
			return &ucs2Encoder{}
		case "GBK-EUC-H", "GBK-EUC-V":
			return newGBKEncoder()
		case "UniGB-UTF16-H":
			return &ucs2Encoder{}
		default:
			if DebugOn {
				println("unknown encoding", enc.Name())
			}
			return &nopEncoder{}
		}
	case Dict:
		return &dictEncoder{enc.Key("Differences")}
	case Null:
		return &byteEncoder{&pdfDocEncoding}
	default:
		if DebugOn {
			println("unexpected encoding", enc.String())
		}
		return &nopEncoder{}
	}
}

type dictEncoder struct {
	v Value
}

func (e *dictEncoder) Decode(raw string) (text string) {
	r := make([]rune, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		ch := rune(raw[i])
		n := -1
		for j := 0; j < e.v.Len(); j++ {
			x := e.v.Index(j)
			if x.Kind() == Integer {
				n = int(x.Int64())
				continue
			}
			if x.Kind() == Name {
				if int(raw[i]) == n {
					r := nameToRune[x.Name()]
					if r != 0 {
						ch = r
						break
					}
				}
				n++
			}
		}
		r = append(r, ch)
	}
	return string(r)
}

// A TextEncoding represents a mapping between
// font code points and UTF-8 text.
type TextEncoding interface {
	// Decode returns the UTF-8 text corresponding to
	// the sequence of code points in raw.
	Decode(raw string) (text string)
}

type nopEncoder struct {
}

func (e *nopEncoder) Decode(raw string) (text string) {
	return raw
}

type ucs2Encoder struct{}

func (e *ucs2Encoder) Decode(raw string) (text string) {
	return utf16Decode(raw)
}

func newGBKEncoder() TextEncoding {
	return &xTextEncoder{decoder: simplifiedchinese.GBK.NewDecoder()}
}

type xTextEncoder struct {
	decoder *encoding.Decoder
}

func (e *xTextEncoder) Decode(raw string) (text string) {
	// Official decoders generally do not return errors
	// when they encounter bad bytes, so the fallback is rarely triggered.
	var err error
	text, err = e.decoder.String(raw)
	if err != nil {
		if DebugOn {
			println("xText decode error:", err)
		}
		return raw
	}
	return text
}

type byteEncoder struct {
	table *[256]rune
}

func (e *byteEncoder) Decode(raw string) (text string) {
	r := make([]rune, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		r = append(r, e.table[raw[i]])
	}
	return string(r)
}

type byteRange struct {
	low  string
	high string
}

type bfchar struct {
	orig string
	repl string
}

type bfrange struct {
	lo  string
	hi  string
	dst Value
}

type cmap struct {
	space   [4][]byteRange // codespace range
	bfrange []bfrange
	bfchar  []bfchar
}

func (m *cmap) Decode(raw string) (text string) {
	var r []rune
Parse:
	for len(raw) > 0 {
		for n := 1; n <= 4 && n <= len(raw); n++ { // number of digits in character replacement (1-4 possible)
			for _, space := range m.space[n-1] { // find matching codespace Ranges for number of digits
				if space.low <= raw[:n] && raw[:n] <= space.high { // see if value is in range
					text := raw[:n]
					raw = raw[n:]
					for _, bfchar := range m.bfchar { // check for matching bfchar
						if len(bfchar.orig) == n && bfchar.orig == text {
							r = append(r, []rune(utf16Decode(bfchar.repl))...)
							continue Parse
						}
					}
					for _, bfrange := range m.bfrange { // check for matching bfrange
						if len(bfrange.lo) == n && bfrange.lo <= text && text <= bfrange.hi {
							if bfrange.dst.Kind() == String {
								s := bfrange.dst.RawString()
								if bfrange.lo != text { // value isn't at the beginning of the range so scale result
									s = addOffset(s, beUint(text)-beUint(bfrange.lo))
								}
								r = append(r, []rune(utf16Decode(s))...)
								continue Parse
							}
							if bfrange.dst.Kind() == Array {
								n := text[len(text)-1] - bfrange.lo[len(bfrange.lo)-1]
								v := bfrange.dst.Index(int(n))
								if v.Kind() == String {
									s := v.RawString()
									r = append(r, []rune(utf16Decode(s))...)
									continue Parse
								}
								if DebugOn {
									fmt.Printf("array %v\n", bfrange.dst)
								}
							} else {
								if DebugOn {
									fmt.Printf("unknown dst %v\n", bfrange.dst)
								}
							}
							r = append(r, noRune)
							continue Parse
						}
					}
					r = append(r, noRune)
					continue Parse
				}
			}
		}
		if DebugOn {
			println("no code space found")
		}
		r = append(r, noRune)
		raw = raw[1:]
	}
	return string(r)
}

func readCmap(toUnicode Value) *cmap {
	n := -1
	var m cmap
	ok := true
	Interpret(toUnicode, func(stk *Stack, op string) {
		if !ok {
			return
		}
		switch op {
		case "findresource":
			stk.Pop() // category
			stk.Pop() // key
			stk.Push(newDict())
		case "begincmap":
			stk.Push(newDict())
		case "endcmap":
			stk.Pop()
		case "begincodespacerange":
			n = int(stk.Pop().Int64())
		case "endcodespacerange":
			if n < 0 {
				if DebugOn {
					println("missing begincodespacerange")
				}
				ok = false
				return
			}
			for i := 0; i < n; i++ {
				hi, lo := stk.Pop().RawString(), stk.Pop().RawString()
				if len(lo) == 0 || len(lo) != len(hi) {
					if DebugOn {
						println("bad codespace range")
					}
					ok = false
					return
				}
				m.space[len(lo)-1] = append(m.space[len(lo)-1], byteRange{lo, hi})
			}
			n = -1
		case "beginbfchar":
			n = int(stk.Pop().Int64())
		case "endbfchar":
			if n < 0 {
				panic("missing beginbfchar")
			}
			for i := 0; i < n; i++ {
				repl, orig := stk.Pop().RawString(), stk.Pop().RawString()
				m.bfchar = append(m.bfchar, bfchar{orig, repl})
			}
		case "beginbfrange":
			n = int(stk.Pop().Int64())
		case "endbfrange":
			if n < 0 {
				panic("missing beginbfrange")
			}
			for i := 0; i < n; i++ {
				dst, srcHi, srcLo := stk.Pop(), stk.Pop().RawString(), stk.Pop().RawString()
				m.bfrange = append(m.bfrange, bfrange{srcLo, srcHi, dst})
			}
		case "defineresource":
			stk.Pop().Name() // category
			value := stk.Pop()
			stk.Pop().Name() // key
			stk.Push(value)
		default:
			if DebugOn {
				println("interp\t", op)
			}
		}
	})
	if !ok {
		return nil
	}
	return &m
}

type matrix [3][3]float64

var ident = matrix{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}

func (m matrix) mul(n matrix) matrix {
	var r matrix
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			for k := 0; k < 3; k++ {
				r[i][j] += m[i][k] * n[k][j]
			}
		}
	}
	return r
}

func (m matrix) transform(x, y float64) (float64, float64) {
	// [x y 1] * m
	x1 := x*m[0][0] + y*m[1][0] + m[2][0]
	y1 := x*m[0][1] + y*m[1][1] + m[2][1]
	return x1, y1
}

// A Text represents a single piece of text drawn on a page.
type Text struct {
	Font     string  // the font used
	FontSize float64 // the font size, in points (1/72 of an inch)
	Tr       int     // text rendering mode
	X        float64 // the X coordinate, in points, increasing left to right
	Y        float64 // the Y coordinate, in points, increasing bottom to top
	W        float64 // the width of the text, in points
	H        float64 // the height of the text, in points
	S        string  // the actual UTF-8 text
}

// A Path represents a single piece of path drawn on a page.
type Path struct {
	Rect         [][4]float64   // points defined by re
	StartPoint   [2]float64     // start point of the path
	CurrentPoint [2]float64     // current point of the path
	Path         [][][2]float64 // points of sub paths
	Operator     string         // Path-Painting Operator
}

// Close sub paths.
func (p *Path) Close() {
	for i, points := range p.Path {
		first := points[0]
		last := points[len(points)-1]
		if last != first {
			p.Path[i] = append(p.Path[i], first)
		}
	}
}

// A Ref represents a reference to an XObject on the page.
type Ref struct {
	Subtype string  // XObject subtype
	Name    string  // Path to the XObject, split by "."
	X       float64 // X coordinate, in points
	Y       float64 // Y coordinate, in points
	H       float64 // height, in points, maybe negative
	W       float64 // width, in points, maybe negative
}

// Content describes the basic content on a page: the text and any drawn rectangles.
type Content struct {
	Text []Text
	Path []Path
	Ref  []Ref
}

type gstate struct {
	Tc    float64
	Tw    float64
	Th    float64
	Tl    float64
	Tf    Font
	Tfs   float64
	Tmode int
	Trise float64
	Tm    matrix
	Tlm   matrix
	Trm   matrix
	CTM   matrix
}

func (g gstate) text(w0 float64, tr int, ch rune) Text {
	font := g.Tf.BaseFont()
	if i := strings.Index(font, "+"); i >= 0 {
		font = font[i+1:]
	}

	m := g.Tm.mul(g.CTM)
	a, b, c, d, e, f := m[0][0], m[0][1], m[1][0], m[1][1], m[2][0], m[2][1]
	size := math.Hypot(a, b) * g.Tfs * g.Th

	return Text{
		Font:     font,
		FontSize: size,
		Tr:       tr,
		X:        e,
		Y:        f + g.Trise,
		W:        w0 * size,
		H:        math.Hypot(c, d) * g.Tfs,
		S:        string(ch),
	}
}

// popArgs pops every value currently on the stack and returns them with the
// bottom of the stack at args[0], matching the operand order expected by PDF
// content-stream operators.
func popArgs(stk *Stack) []Value {
	n := stk.Len()
	args := make([]Value, n)
	for i := n - 1; i >= 0; i-- {
		args[i] = stk.Pop()
	}
	return args
}

// recoverTo recovers from a panic raised while parsing PDF content and stores
// it in err, after calling reset to discard any partially built result. It is
// meant to be deferred by methods that use panic-based parse error handling.
func recoverTo(err *error, reset func()) {
	if r := recover(); r != nil {
		reset()
		*err = errors.New(fmt.Sprint(r))
	}
}

// decodeText decodes raw font code points with enc and returns UTF-8 text.
func decodeText(enc TextEncoding, raw string) string {
	var b strings.Builder
	for _, ch := range enc.Decode(raw) {
		b.WriteRune(ch)
	}
	return b.String()
}

// GetPlainText returns the page's all text without format.
func (p Page) GetPlainText() (result string, err error) {
	defer recoverTo(&err, func() { result = "" })

	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return "", nil
	}

	strm := p.V.Key("Contents")

	fonts := make(map[string]Font)
	for _, font := range p.Fonts() {
		f := p.Font(font)
		fonts[font] = f
	}

	result = getPlainText(strm, fonts, func(name string) string {
		return p.XObject(name).getPlainText(map[objptr]struct{}{})
	})
	return
}

func getPlainText(v Value, fonts map[string]Font, do func(name string) string) string {
	var enc TextEncoding = &nopEncoder{}

	var textBuilder bytes.Buffer
	showText := func(s string) {
		textBuilder.WriteString(decodeText(enc, s))
	}
	addText := func(s string) {
		textBuilder.WriteString(s)
	}

	Interpret(v, func(stk *Stack, op string) {
		args := popArgs(stk)

		switch op {
		default:
			return
		case "T*": // move to start of next line
			addText("\n")
		case "Tf": // set text font and size
			if len(args) != 2 {
				panic("bad TL")
			}
			if font, ok := fonts[args[0].Name()]; ok {
				enc = font.Encoder()
			} else {
				enc = &nopEncoder{}
			}
		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}
			showText(args[0].RawString())
		case "TJ": // show text, allowing individual glyph positioning
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					showText(x.RawString())
				}
			}
		case "Do":
			if len(args) != 1 {
				panic("bad Do operator")
			}
			name := args[0].Name()
			text := do(name)
			addText(text)
		}
	})
	return textBuilder.String()
}

// Column represents the contents of a column
type Column struct {
	Position int64
	Content  TextVertical
}

// Columns is a list of column
type Columns []*Column

// GetTextByColumn returns the page's all text grouped by column
func (p Page) GetTextByColumn() (result Columns, err error) {
	defer recoverTo(&err, func() { result = Columns{} })

	showText := func(enc TextEncoding, currentX, currentY float64, s string) {
		text := Text{
			S: decodeText(enc, s),
			X: currentX,
			Y: currentY,
		}

		var currentColumn *Column
		columnFound := false
		for _, column := range result {
			if int64(currentX) == column.Position {
				currentColumn = column
				columnFound = true
				break
			}
		}

		if !columnFound {
			currentColumn = &Column{
				Position: int64(currentX),
				Content:  TextVertical{},
			}
			result = append(result, currentColumn)
		}

		currentColumn.Content = append(currentColumn.Content, text)
	}

	p.walkTextBlocks(showText)

	for _, column := range result {
		sort.Sort(column.Content)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position < result[j].Position
	})

	return result, err
}

// Row represents the contents of a row
type Row struct {
	Position int64
	Content  TextHorizontal
}

// Rows is a list of rows
type Rows []*Row

// GetTextByRow returns the page's all text grouped by rows
func (p Page) GetTextByRow() (result Rows, err error) {
	defer recoverTo(&err, func() { result = Rows{} })

	showText := func(enc TextEncoding, currentX, currentY float64, s string) {
		text := Text{
			S: decodeText(enc, s),
			X: currentX,
			Y: currentY,
		}

		var currentRow *Row
		rowFound := false
		for _, row := range result {
			if int64(currentY) == row.Position {
				currentRow = row
				rowFound = true
				break
			}
		}

		if !rowFound {
			currentRow = &Row{
				Position: int64(currentY),
				Content:  TextHorizontal{},
			}
			result = append(result, currentRow)
		}

		currentRow.Content = append(currentRow.Content, text)
	}

	p.walkTextBlocks(showText)

	for _, row := range result {
		sort.Sort(row.Content)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position > result[j].Position
	})

	return result, err
}

func (p Page) walkTextBlocks(walker func(enc TextEncoding, x, y float64, s string)) {
	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return
	}

	strm := p.V.Key("Contents")

	fonts := make(map[string]*Font)
	for _, font := range p.Fonts() {
		f := p.Font(font)
		fonts[font] = &f
	}

	var enc TextEncoding = &nopEncoder{}
	var currentX, currentY float64
	Interpret(strm, func(stk *Stack, op string) {
		args := popArgs(stk)

		// if DebugOn {
		// 	fmt.Println(op, "->", args)
		// }

		switch op {
		default:
			return
		case "T*": // move to start of next line
		case "Tf": // set text font and size
			if len(args) != 2 {
				panic("bad TL")
			}

			if font, ok := fonts[args[0].Name()]; ok {
				enc = font.Encoder()
			} else {
				enc = &nopEncoder{}
			}
		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}

			walker(enc, currentX, currentY, args[0].RawString())
		case "TJ": // show text, allowing individual glyph positioning
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					walker(enc, currentX, currentY, x.RawString())
				}
			}
		case "Td":
			walker(enc, currentX, currentY, "")
		case "Tm":
			currentX = args[4].Float64()
			currentY = args[5].Float64()
		}
	})
}

// Content returns the page's content.
func (p Page) Content() Content {
	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return Content{}
	}
	strm := p.V.Key("Contents")

	g := gstate{
		Th:  1,
		CTM: ident,
	}
	fonts := make(map[string]Font)
	for _, font := range p.Fonts() {
		f := p.Font(font)
		fonts[font] = f
	}

	return parseContent(container{
		prefix:  "",
		v:       strm,
		g:       g,
		fonts:   fonts,
		st:      map[objptr]struct{}{},
		xObject: p.XObject,
	})
}

type container struct {
	prefix  string
	v       Value
	g       gstate
	fonts   map[string]Font
	st      map[objptr]struct{}
	xObject func(name string) XObject
}

func parseContent(c container) (r Content) {
	var enc TextEncoding = &nopEncoder{}
	showText := func(s string) {
		n := 0
		decoded := enc.Decode(s)
		for _, ch := range decoded {
			var w0 float64
			if n < len(s) {
				// TODO: Typo0 font's unit is 2-bytes-width.
				w0 = c.g.Tf.Width(int(s[n]))
			}
			n++

			r.Text = append(r.Text, c.g.text(w0, c.g.Tmode, ch))

			tx := w0*c.g.Tfs + c.g.Tc
			tx *= c.g.Th
			c.g.Tm = matrix{{1, 0, 0}, {0, 1, 0}, {tx, 0, 1}}.mul(c.g.Tm)
		}
	}

	var gstack []gstate
	var cp Path
	Interpret(c.v, func(stk *Stack, op string) {
		args := popArgs(stk)
		switch op {
		default:
			// if DebugOn {
			// 	fmt.Println(op, args)
			// }
			return

		case "cm": // update g.CTM
			if len(args) != 6 {
				panic("bad g.Tm")
			}
			var m matrix
			for i := 0; i < 6; i++ {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			c.g.CTM = m.mul(c.g.CTM)

		case "gs": // set parameters from graphics state resource
			//gs := p.Resources().Key("ExtGState").Key(args[0].Name())
			//font := gs.Key("Font")
			//if font.Kind() == Array && font.Len() == 2 {
			// if DebugOn {
			// 	fmt.Println("FONT", font)
			// }
			//}

		case "re": // rectangle
			if len(args) != 4 {
				panic("bad re")
			}
			x, y, w, h := args[0].Float64(), args[1].Float64(), args[2].Float64(), args[3].Float64()
			x1, y1 := c.g.CTM.transform(x, y)
			x2, y2 := c.g.CTM.transform(x+w, y+h)
			cp.Rect = append(cp.Rect, [4]float64{x1, y1, x2, y2})

		case "m": // move to
			if len(args) != 2 {
				panic("bad m")
			}
			x, y := args[0].Float64(), args[1].Float64()
			x1, y1 := c.g.CTM.transform(x, y)
			cp.StartPoint = [2]float64{x1, y1}
			cp.CurrentPoint = [2]float64{x1, y1}
			cp.Path = append(cp.Path, [][2]float64{})

		case "l": // line to
			if len(args) != 2 {
				panic("bad l")
			}
			x, y := args[0].Float64(), args[1].Float64()
			x1, y1 := c.g.CTM.transform(x, y)
			cp.CurrentPoint = [2]float64{x1, y1}
			if len(cp.Path[len(cp.Path)-1]) == 0 {
				cp.Path[len(cp.Path)-1] = append(cp.Path[len(cp.Path)-1], cp.StartPoint)
			}
			cp.Path[len(cp.Path)-1] = append(cp.Path[len(cp.Path)-1], cp.CurrentPoint)

		case "h": // close path
			if cp.CurrentPoint != cp.StartPoint {
				cp.CurrentPoint = cp.StartPoint
				cp.Path[len(cp.Path)-1] = append(cp.Path[len(cp.Path)-1], cp.CurrentPoint)
			}
			cp.Path = append(cp.Path, [][2]float64{})

		case "s", // close and stroke
			"b",  // close, fill, and stroke
			"b*": // close, fill, and stroke with even-odd rule
			cp.Close()
			cp.Operator = op
			r.Path = append(r.Path, cp)
			cp = Path{}

		case "S", // stroke
			"f", "F", "f*", // fill
			"B", "B*", // fill and stroke
			"n": // clip
			cp.Operator = op
			r.Path = append(r.Path, cp)
			cp = Path{}

		case "q": // save graphics state
			gstack = append(gstack, c.g)

		case "Q": // restore graphics state
			n := len(gstack) - 1
			c.g = gstack[n]
			gstack = gstack[:n]

		case "BT": // begin text (reset text matrix and line matrix)
			c.g.Tm = ident
			c.g.Tlm = c.g.Tm

		case "ET": // end text

		case "T*": // move to start of next line
			x := matrix{{1, 0, 0}, {0, 1, 0}, {0, -c.g.Tl, 1}}
			c.g.Tlm = x.mul(c.g.Tlm)
			c.g.Tm = c.g.Tlm

		case "Tc": // set character spacing
			if len(args) != 1 {
				panic("bad g.Tc")
			}
			c.g.Tc = args[0].Float64()

		case "TD": // move text position and set leading
			if len(args) != 2 {
				panic("bad Td")
			}
			c.g.Tl = -args[1].Float64()
			fallthrough
		case "Td": // move text position
			if len(args) != 2 {
				panic("bad Td")
			}
			tx := args[0].Float64()
			ty := args[1].Float64()
			x := matrix{{1, 0, 0}, {0, 1, 0}, {tx, ty, 1}}
			c.g.Tlm = x.mul(c.g.Tlm)
			c.g.Tm = c.g.Tlm

		case "Tf": // set text font and size
			if len(args) != 2 {
				panic("bad TL")
			}
			f := args[0].Name()
			c.g.Tf = c.fonts[f]
			enc = c.g.Tf.Encoder()
			if enc == nil {
				if DebugOn {
					println("no cmap for", f)
				}
				enc = &nopEncoder{}
			}
			c.g.Tfs = args[1].Float64()

		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			c.g.Tw = args[0].Float64()
			c.g.Tc = args[1].Float64()
			args = args[2:]
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			x := matrix{{1, 0, 0}, {0, 1, 0}, {0, -c.g.Tl, 1}}
			c.g.Tlm = x.mul(c.g.Tlm)
			c.g.Tm = c.g.Tlm
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}
			showText(args[0].RawString())

		case "TJ": // show text, allowing individual glyph positioning
			tm := c.g.Tm
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					showText(x.RawString())
				} else {
					tx := -x.Float64() / 1000 * c.g.Tfs * c.g.Th
					c.g.Tm = matrix{{1, 0, 0}, {0, 1, 0}, {tx, 0, 1}}.mul(c.g.Tm)
				}
			}
			c.g.Tm = tm

		case "TL": // set text leading
			if len(args) != 1 {
				panic("bad TL")
			}
			c.g.Tl = args[0].Float64()

		case "Tm": // set text matrix and line matrix
			if len(args) != 6 {
				panic("bad g.Tm")
			}
			var m matrix
			for i := 0; i < 6; i++ {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			c.g.Tm = m
			c.g.Tlm = m

		case "Tr": // set text rendering mode
			if len(args) != 1 {
				panic("bad Tr")
			}
			c.g.Tmode = int(args[0].Int64())

		case "Ts": // set text rise
			if len(args) != 1 {
				panic("bad Ts")
			}
			c.g.Trise = args[0].Float64()

		case "Tw": // set word spacing
			if len(args) != 1 {
				panic("bad g.Tw")
			}
			c.g.Tw = args[0].Float64()

		case "Tz": // set horizontal text scaling
			if len(args) != 1 {
				panic("bad Tz")
			}
			c.g.Th = args[0].Float64() / 100

		case "Do":
			if len(args) != 1 {
				panic("bad Do operator")
			}
			name := args[0].Name()
			obj := c.xObject(name)

			var x1, y1, x2, y2 float64
			switch t := obj.Subtype(); t {
			case "Form":
				bbox := obj.V.Key("BBox")
				x1 = bbox.Index(0).Float64()
				y1 = bbox.Index(1).Float64()
				x2 = bbox.Index(2).Float64()
				y2 = bbox.Index(3).Float64()
			case "Image":
				x1, y1, x2, y2 = 0, 0, 1, 1
			case "PS": // do nothing
			default:
				if DebugOn {
					fmt.Printf("unsupported XObject subtype: %s\n", t)
				}
			}
			x1, y1 = c.g.CTM.transform(x1, y1)
			x2, y2 = c.g.CTM.transform(x2, y2)

			if c.prefix != "" {
				name = c.prefix + "." + name
			}
			ref := Ref{
				Subtype: obj.Subtype(),
				Name:    name,
				X:       x1,
				Y:       y1,
				H:       y2 - y1,
				W:       x2 - x1,
			}
			r.Ref = append(r.Ref, ref)

			r2 := obj.content(name, c.g, c.st)
			r.Text = append(r.Text, r2.Text...)
			r.Path = append(r.Path, r2.Path...)
			r.Ref = append(r.Ref, r2.Ref...)
		}
	})
	return
}

// TextVertical implements sort.Interface for sorting
// a slice of Text values in vertical order, top to bottom,
// and then left to right within a line.
type TextVertical []Text

func (x TextVertical) Len() int      { return len(x) }
func (x TextVertical) Swap(i, j int) { x[i], x[j] = x[j], x[i] }
func (x TextVertical) Less(i, j int) bool {
	if x[i].Y != x[j].Y {
		return x[i].Y > x[j].Y
	}
	return x[i].X < x[j].X
}

// TextHorizontal implements sort.Interface for sorting
// a slice of Text values in horizontal order, left to right,
// and then top to bottom within a column.
type TextHorizontal []Text

func (x TextHorizontal) Len() int      { return len(x) }
func (x TextHorizontal) Swap(i, j int) { x[i], x[j] = x[j], x[i] }
func (x TextHorizontal) Less(i, j int) bool {
	if x[i].X != x[j].X {
		return x[i].X < x[j].X
	}
	return x[i].Y > x[j].Y
}

// An Outline is a tree describing the outline (also known as the table of contents)
// of a document.
type Outline struct {
	Title string    // title for this element
	Child []Outline // child elements
}

// Outline returns the document outline.
// The Outline returned is the root of the outline tree and typically has no Title itself.
// That is, the children of the returned root are the top-level entries in the outline.
func (r *Reader) Outline() Outline {
	return buildOutline(r.Trailer().Key("Root").Key("Outlines"))
}

func buildOutline(entry Value) Outline {
	var x Outline
	x.Title = entry.Key("Title").Text()
	for child := entry.Key("First"); child.Kind() == Dict; child = child.Key("Next") {
		x.Child = append(x.Child, buildOutline(child))
	}
	return x
}

// beUint reads a big-endian code of up to 4 bytes.
func beUint(s string) uint32 {
	var v uint32
	for i := 0; i < len(s); i++ {
		v = v<<8 | uint32(s[i])
	}
	return v
}

// addOffset adds off to the big-endian value in s, keeping its width and carrying across bytes.
func addOffset(s string, off uint32) string {
	b := []byte(s)
	carry := off
	for i := len(b) - 1; i >= 0 && carry > 0; i-- {
		sum := uint32(b[i]) + carry&0xff
		b[i] = byte(sum)
		carry = carry>>8 + sum>>8
	}
	return string(b)
}

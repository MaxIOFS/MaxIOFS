package s3compat

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

var errSelectDelimiter = errors.New("the field delimiter is the quote, comment or record delimiter too")

// selectRecordDelimiter is the delimiter a request asks for, a newline unless
// it says. AWS's own examples spell it \n.
func selectRecordDelimiter(asked string) string {
	if asked == "" {
		return "\n"
	}
	return strings.NewReplacer(`\r`, "\r", `\n`, "\n").Replace(asked)
}

// selectChar is the character an option gives, or byDefault.
func selectChar(asked, byDefault string) string {
	if asked == "" {
		return byDefault
	}
	_, size := utf8.DecodeRuneInString(asked)
	return asked[:size]
}

// csvSource reads the records of a CSV, and says where the last one ended.
type csvSource interface {
	Read() ([]string, error)
	InputOffset() int64
}

// newCSVSource reads r as cfg says: encoding/csv does it, unless cfg divides
// records or quotes fields in a way of its own.
func newCSVSource(r io.Reader, cfg *selectCSVIn) csvSource {
	record := selectRecordDelimiter(cfg.RecordDelimiter)
	quote := selectChar(cfg.QuoteCharacter, `"`)
	escape := selectChar(cfg.QuoteEscapeCharacter, quote)
	comma := selectComma(cfg.FieldDelimiter)
	// Trimmed, the space of an empty field divided by spaces is taken for it.
	trim := !unicode.IsSpace(comma)
	if (record != "\n" && record != "\r\n") || quote != `"` || escape != quote {
		return &csvDialect{r: bufio.NewReader(r), comma: string(comma), record: record, quote: quote, escape: escape,
			comment: selectChar(cfg.Comments, ""), trim: trim}
	}
	cr := csv.NewReader(r)
	cr.Comma = comma
	cr.Comment, _ = utf8.DecodeRuneInString(cfg.Comments)
	if cfg.Comments == "" {
		cr.Comment = 0
	}
	cr.LazyQuotes = true
	cr.TrimLeadingSpace = trim
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true // the record is copied into the insert before the next read
	return cr
}

// csvDialect reads a CSV with delimiters and quotes of its own, as leniently
// as encoding/csv reads the usual ones.
type csvDialect struct {
	r                                     *bufio.Reader
	comma, record, quote, escape, comment string
	trim                                  bool
	offset                                int64
}

func (c *csvDialect) InputOffset() int64 { return c.offset }

// take reads s when it comes next.
func (c *csvDialect) take(s string) bool {
	if s == "" {
		return false
	}
	if next, _ := c.r.Peek(len(s)); string(next) != s {
		return false
	}
	n, _ := c.r.Discard(len(s))
	c.offset += int64(n)
	return true
}

// recordEnds reads the end of a record when it comes next.
func (c *csvDialect) recordEnds() bool {
	return (c.record == "\n" && c.take("\r\n")) || c.take(c.record)
}

func (c *csvDialect) readByte() (byte, error) {
	b, err := c.r.ReadByte()
	if err == nil {
		c.offset++
	}
	return b, err
}

// Read is the next record, past empty ones and comments; io.EOF after the last.
func (c *csvDialect) Read() ([]string, error) {
	if c.comma == c.quote || c.comma == c.record || c.comma == c.comment {
		return nil, errSelectDelimiter
	}
	for {
		if _, err := c.r.Peek(1); err != nil {
			return nil, err
		}
		if c.take(c.comment) {
			for !c.recordEnds() {
				if _, err := c.readByte(); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !c.recordEnds() {
			break
		}
	}
	var fields []string
	for {
		field, last, err := c.field()
		if err != nil {
			return nil, err
		}
		if fields = append(fields, field); last {
			return fields, nil
		}
	}
}

// field is the next field of a record, and whether it is its last.
func (c *csvDialect) field() (value string, last bool, err error) {
	if c.trim {
		for c.take(" ") || c.take("\t") {
		}
	}
	var field []byte
	quoted := c.take(c.quote)
	for {
		switch {
		case quoted && c.take(c.escape+c.quote):
			field = append(field, c.quote...)
			continue
		case quoted && c.escape != c.quote && c.take(c.escape+c.escape):
			field = append(field, c.escape...)
			continue
		case quoted && c.take(c.quote):
			quoted = false
			continue
		case !quoted && c.take(c.comma):
			return string(field), false, nil
		case !quoted && c.recordEnds():
			return string(field), true, nil
		}
		b, err := c.readByte()
		if err == io.EOF {
			return string(field), true, nil
		}
		if err != nil {
			return "", false, err
		}
		field = append(field, b)
	}
}

// csvAnswer writes records as the CSV a request asks for.
type csvAnswer struct {
	comma, record, quote string
	always               bool
	escaper              *strings.Replacer
}

func newCSVAnswer(out *selectCSVOut) *csvAnswer {
	if out == nil {
		out = &selectCSVOut{}
	}
	a := &csvAnswer{comma: string(selectComma(out.FieldDelimiter)), record: selectRecordDelimiter(out.RecordDelimiter),
		quote: selectChar(out.QuoteCharacter, `"`), always: strings.EqualFold(out.QuoteFields, "ALWAYS")}
	escape := selectChar(out.QuoteEscapeCharacter, a.quote)
	if escape == a.quote {
		a.escaper = strings.NewReplacer(a.quote, a.quote+a.quote)
	} else {
		a.escaper = strings.NewReplacer(a.quote, escape+a.quote, escape, escape+escape)
	}
	return a
}

// append writes a record of fields to w.
func (a *csvAnswer) append(w io.StringWriter, fields []string) error {
	if a.comma == a.quote || a.comma == a.record || a.comma == "\n" || a.comma == "\r" {
		return errSelectDelimiter
	}
	for i, field := range fields {
		if a.always || a.needsQuotes(field) {
			field = a.quote + a.escaper.Replace(field) + a.quote
		}
		if i > 0 {
			field = a.comma + field
		}
		if _, err := w.WriteString(field); err != nil {
			return fmt.Errorf("writing CSV: %w", err)
		}
	}
	_, err := w.WriteString(a.record)
	return err
}

// needsQuotes reports a field that would not read back as it is, by the rules
// of encoding/csv.
func (a *csvAnswer) needsQuotes(field string) bool {
	if field == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(field)
	return field == `\.` || unicode.IsSpace(first) || strings.ContainsAny(field, "\r\n") ||
		strings.Contains(field, a.comma) || strings.Contains(field, a.quote) || strings.Contains(field, a.record)
}

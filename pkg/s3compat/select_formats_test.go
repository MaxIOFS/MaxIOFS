package s3compat

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selected is what a query over data answers.
func selected(t *testing.T, in selectInputSerial, out selectOutputSerial, data, query string) string {
	t.Helper()
	db := openTestDB(t)
	_, err := (&Handler{}).loadSelectInput(db, in, strings.NewReader(data))
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = streamSelectResults(context.Background(), &buf, db, query, out, nil)
	require.NoError(t, err)
	var records strings.Builder
	for _, msg := range parseEventMessages(t, buf.Bytes()) {
		if msg.EventType == "Records" {
			records.WriteString(msg.Payload)
		}
	}
	return records.String()
}

// The values of JSON lines keep their types: numbers compare and are returned
// as numbers, null and a field a record has not are NULL.
func TestSelectJSONLinesKeepTheirTypes(t *testing.T) {
	jsonIn, jsonOut := selectInputSerial{JSON: &selectJSONIn{Type: "LINES"}}, selectOutputSerial{JSON: &selectJSONOut{}}
	people := `{"n":"A","age":9,"zip":"007"}` + "\n" + `{"n":"B","age":30,"zip":"08"}` + "\n" + `{"n":"C","age":100,"zip":"12"}`
	for _, c := range []struct{ data, query, want string }{
		{people, "SELECT s.n FROM S3Object s WHERE s.age > 25", `{"n":"B"}` + "\n" + `{"n":"C"}` + "\n"},
		{people, "SELECT MAX(s.age) AS m, SUM(s.age) AS t FROM S3Object s", `{"m":100,"t":139}` + "\n"},
		{people, "SELECT n FROM S3Object WHERE age = '30'", `{"n":"B"}` + "\n"},
		{people, "SELECT zip FROM S3Object WHERE n = 'A'", `{"zip":"007"}` + "\n"},
		{people, "SELECT n FROM S3Object WHERE zip = 12", `{"n":"C"}` + "\n"},
		{`{"v":12345678901234567}` + "\n" + `{"v":1.5}` + "\n" + `{"v":-2e3}`, "SELECT v FROM S3Object", `{"v":12345678901234567}` + "\n" + `{"v":1.5}` + "\n" + `{"v":-2000}` + "\n"},
		{`{"a":null}` + "\n" + `{}` + "\n" + `{"a":7,"b":null}` + "\n" + `{"b":"x"}`, "SELECT COUNT(*) AS n FROM S3Object WHERE a IS NULL", `{"n":3}` + "\n"},
		{`{"a":null}` + "\n" + `{"a":30}` + "\n" + `{"a":9}`, "SELECT a FROM S3Object WHERE a > 25", `{"a":30}` + "\n"},
		{`{"a":null}` + "\n" + `{"a":null}`, "SELECT a FROM S3Object", `{"a":null}` + "\n" + `{"a":null}` + "\n"},
		{`{"o":{"id":12345678901234567},"b":true}`, "SELECT o, b FROM S3Object", `{"o":"{\"id\":12345678901234567}","b":"true"}` + "\n"},
	} {
		assert.Equal(t, c.want, selected(t, jsonIn, jsonOut, c.data, c.query), "%s over %s", c.query, c.data)
	}
}

// Every option of a CSV is followed as it is read.
func TestSelectCSVInputOptions(t *testing.T) {
	out := selectOutputSerial{JSON: &selectJSONOut{}}
	rows := func(want ...string) string { return strings.Join(want, "\n") + "\n" }
	for name, c := range map[string]struct {
		in         selectCSVIn
		data, want string
	}{
		"record delimiter":           {selectCSVIn{RecordDelimiter: ";"}, "a,b;c,\"d;\"\"e\"\n;f,g", rows(`{"_1":"a","_2":"b"}`, `{"_1":"c","_2":"d;\"e\n"}`, `{"_1":"f","_2":"g"}`)},
		"longer record delimiter":    {selectCSVIn{RecordDelimiter: "||"}, "a,b|c||d,e||", rows(`{"_1":"a","_2":"b|c"}`, `{"_1":"d","_2":"e"}`)},
		"carriage returns":           {selectCSVIn{RecordDelimiter: "\r"}, "a,b\rc,d\r", rows(`{"_1":"a","_2":"b"}`, `{"_1":"c","_2":"d"}`)},
		"a newline spelled out":      {selectCSVIn{RecordDelimiter: `\n`}, "a,b\nc,d\n", rows(`{"_1":"a","_2":"b"}`, `{"_1":"c","_2":"d"}`)},
		"quote character":            {selectCSVIn{QuoteCharacter: "'"}, "'a,1',\"b\"\r\n'it''s\nso',c\r\n", rows(`{"_1":"a,1","_2":"\"b\""}`, `{"_1":"it's\nso","_2":"c"}`)},
		"quote escape":               {selectCSVIn{QuoteEscapeCharacter: `\`}, `"a \"b\", c",C:\d` + "\n" + `"x\\",y`, rows(`{"_1":"a \"b\", c","_2":"C:\\d"}`, `{"_1":"x\\","_2":"y"}`)},
		"comments":                   {selectCSVIn{Comments: "#"}, "#x,y\na,b\n#z\nc,#d\n", rows(`{"_1":"a","_2":"b"}`, `{"_1":"c","_2":"#d"}`)},
		"comments, record delimiter": {selectCSVIn{Comments: "#", RecordDelimiter: ";"}, "#x,y;a,b;;c,#d;#z", rows(`{"_1":"a","_2":"b"}`, `{"_1":"c","_2":"#d"}`)},
		"no comments asked":          {selectCSVIn{}, "#x,y\n", rows(`{"_1":"#x","_2":"y"}`)},
		"the defaults spelled out":   {selectCSVIn{RecordDelimiter: "\n", FieldDelimiter: ",", QuoteCharacter: `"`, QuoteEscapeCharacter: `"`}, "a,\"b\"\"c\"\n", rows(`{"_1":"a","_2":"b\"c"}`)},
		"empty fields, header":       {selectCSVIn{FileHeaderInfo: "USE", FieldDelimiter: "|", RecordDelimiter: ";"}, "p|q;|1;2|", rows(`{"p":"","q":"1"}`, `{"p":"2","q":""}`)},
	} {
		assert.Equal(t, c.want, selected(t, selectInputSerial{CSV: &c.in}, out, c.data, "SELECT * FROM S3Object"), name)
	}
}

// Every option of the answer is followed as it is written.
func TestSelectOutputOptions(t *testing.T) {
	in := selectInputSerial{CSV: &selectCSVIn{FieldDelimiter: "|"}}
	data := "a|x,y|it's\nb||3\n"
	csvOut := func(o selectCSVOut) selectOutputSerial { return selectOutputSerial{CSV: &o} }
	for name, c := range map[string]struct {
		out  selectOutputSerial
		want string
	}{
		"defaults":           {csvOut(selectCSVOut{}), "a,\"x,y\",it's\nb,,3\n"},
		"record delimiter":   {csvOut(selectCSVOut{RecordDelimiter: ";"}), `a,"x,y",it's;b,,3;`},
		"always quoted":      {csvOut(selectCSVOut{QuoteFields: "ALWAYS"}), "\"a\",\"x,y\",\"it's\"\n\"b\",\"\",\"3\"\n"},
		"quoted as needed":   {csvOut(selectCSVOut{QuoteFields: "ASNEEDED"}), "a,\"x,y\",it's\nb,,3\n"},
		"quote character":    {csvOut(selectCSVOut{QuoteCharacter: "'"}), "a,'x,y','it''s'\nb,,3\n"},
		"quote escape":       {csvOut(selectCSVOut{QuoteCharacter: "'", QuoteEscapeCharacter: `\`}), "a,'x,y','it\\'s'\nb,,3\n"},
		"JSON, by ;":         {selectOutputSerial{JSON: &selectJSONOut{RecordDelimiter: ";"}}, `{"_1":"a","_2":"x,y","_3":"it's"};{"_1":"b","_2":"","_3":"3"};`},
		"JSON, spelled out ": {selectOutputSerial{JSON: &selectJSONOut{RecordDelimiter: `\n`}}, `{"_1":"a","_2":"x,y","_3":"it's"}` + "\n" + `{"_1":"b","_2":"","_3":"3"}` + "\n"},
	} {
		assert.Equal(t, c.want, selected(t, in, c.out, data, "SELECT * FROM S3Object"), name)
	}
}

// A record is held to its size however the CSV is divided.
func TestSelectHoldsEveryCSVToTheRecordSize(t *testing.T) {
	long := strings.Repeat("x", int(maxSelectRecord)+10)
	_, _, err := loadCSV(openTestDB(t), strings.NewReader("a;"+long+";b"), &selectCSVIn{RecordDelimiter: ";"})
	assert.ErrorIs(t, err, errSelectRecordTooLarge)
	_, _, err = loadCSV(openTestDB(t), endless(';'+1), &selectCSVIn{RecordDelimiter: ";"})
	assert.ErrorIs(t, err, errSelectRecordTooLarge)
}

// A field delimiter that divides or quotes something else too is an error.
func TestSelectRefusesAnAmbiguousDelimiter(t *testing.T) {
	for _, in := range []selectCSVIn{{RecordDelimiter: ";", FieldDelimiter: ";"}, {QuoteCharacter: "'", FieldDelimiter: "'"}, {Comments: ","}, {Comments: ",", RecordDelimiter: ";"}} {
		_, _, err := loadCSV(openTestDB(t), strings.NewReader("a,b\n"), &in)
		assert.Error(t, err, "%+v", in)
	}
}

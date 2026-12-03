package s3compat

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Select request S3 cannot run is refused before the object is read: one
// that is not XML, not SQL, without an expression, with an input or an output
// it does not read, compressed Parquet, or JSON that is not LINES. An object
// that is not there is NoSuchKey; a query that fails is told in the stream.
func TestSelectRefusesWhatItCannotRun(t *testing.T) {
	env := setupCoverageTestEnvironment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "sel", ""))
	grantExactly(t, env.authManager, env.userID, "sel", auth.ActionGetObject)
	_, err := env.objectManager.PutObject(ctx, env.tenantID+"/sel", "rows.csv", bytes.NewReader([]byte("a,b\n1,2\n")), http.Header{})
	require.NoError(t, err)
	user, err := env.authManager.GetUser(ctx, env.userID)
	require.NoError(t, err)
	post := func(key, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/sel/"+key+"?select&select-type=2", strings.NewReader(body))
		req = mux.SetURLVars(req.WithContext(setUserInContext(req.Context(), user)), map[string]string{"bucket": "sel", "object": key})
		rec := httptest.NewRecorder()
		env.handler.SelectObjectContent(rec, req)
		return rec
	}
	request := func(expression, expressionType, input, output string) string {
		return `<SelectObjectContentRequest><Expression>` + expression + `</Expression><ExpressionType>` + expressionType +
			`</ExpressionType><InputSerialization>` + input + `</InputSerialization><OutputSerialization>` + output +
			`</OutputSerialization></SelectObjectContentRequest>`
	}
	const csvIn, csvOut = `<CSV><FileHeaderInfo>USE</FileHeaderInfo></CSV>`, `<CSV/>`

	for name, body := range map[string]string{
		"not XML":                    "not xml",
		"not SQL":                    request("select * from s3object", "XPATH", csvIn, csvOut),
		"no expression":              request(" ", "SQL", csvIn, csvOut),
		"no input it reads":          request("select * from s3object", "SQL", ``, csvOut),
		"no output it writes":        request("select * from s3object", "SQL", csvIn, ``),
		"compressed Parquet":         request("select * from s3object", "SQL", `<CompressionType>GZIP</CompressionType><Parquet/>`, csvOut),
		"JSON that is not LINES":     request("select * from s3object", "SQL", `<JSON><Type>DOCUMENT</Type></JSON>`, csvOut),
		"a compression it cannot do": request("select * from s3object", "SQL", `<CompressionType>ZIP</CompressionType>`+csvIn, csvOut),
	} {
		rec := post("rows.csv", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body.String())
	}

	rec := post("nothing.csv", request("select * from s3object", "SQL", csvIn, csvOut))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "NoSuchKey")

	rec = post("rows.csv", request("select nope from nowhere", "SQL", csvIn, csvOut))
	require.Equal(t, http.StatusOK, rec.Code, "the stream has started")
	var types []string
	for _, event := range parseEventMessages(t, rec.Body.Bytes()) {
		types = append(types, event.EventType)
	}
	assert.NotContains(t, types, "End", "a query that fails does not end as one that ran")
	assert.Contains(t, rec.Body.String(), "QueryFailed")
}

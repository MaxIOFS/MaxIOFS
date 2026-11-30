package bucket

import (
	"encoding/xml"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A CORS document read and written again is the same document: the rule's
// ID, origins, methods, headers and max age.
func TestACORSDocumentRoundTrips(t *testing.T) {
	const doc = `<CORSConfiguration><CORSRule><ID>app</ID><AllowedHeader>*</AllowedHeader>` +
		`<AllowedMethod>GET</AllowedMethod><AllowedMethod>PUT</AllowedMethod><AllowedOrigin>https://app.example.com</AllowedOrigin>` +
		`<ExposeHeader>ETag</ExposeHeader><MaxAgeSeconds>600</MaxAgeSeconds></CORSRule>` +
		`<CORSRule><AllowedMethod>GET</AllowedMethod><AllowedOrigin>*</AllowedOrigin></CORSRule></CORSConfiguration>`
	var read CORSConfigurationXML
	require.NoError(t, xml.Unmarshal([]byte(doc), &read))
	config, err := CORSFromXML(&read)
	require.NoError(t, err)
	require.Len(t, config.CORSRules, 2)
	assert.Equal(t, "app", config.CORSRules[0].ID)
	require.NotNil(t, config.CORSRules[0].MaxAgeSeconds)
	assert.Equal(t, 600, *config.CORSRules[0].MaxAgeSeconds)
	assert.Nil(t, config.CORSRules[1].MaxAgeSeconds, "no max age")

	written, err := xml.Marshal(CORSToXML(config))
	require.NoError(t, err)
	assert.Equal(t, doc, string(written))

	empty, err := xml.Marshal(CORSToXML(nil))
	require.NoError(t, err)
	assert.Equal(t, `<CORSConfiguration></CORSConfiguration>`, string(empty))
}

// A configuration without rules, or a rule without an origin or a method, is
// refused.
func TestACORSDocumentS3RefusesIsRefused(t *testing.T) {
	for doc, want := range map[string]error{
		`<CORSConfiguration></CORSConfiguration>`:                                                        ErrCORSNoRules,
		`<CORSConfiguration><CORSRule><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>`: ErrCORSNoOrigin,
		`<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin></CORSRule></CORSConfiguration>`:   ErrCORSNoMethod,
	} {
		var read CORSConfigurationXML
		require.NoError(t, xml.Unmarshal([]byte(doc), &read))
		_, err := CORSFromXML(&read)
		assert.ErrorIs(t, err, want, doc)
	}
}

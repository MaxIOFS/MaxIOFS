package oauth

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/maxiofs/maxiofs/internal/idp"
)

// microsoftSignInHosts are the hosts of Microsoft Entra ID's sign-in, in each
// of Microsoft's clouds.
var microsoftSignInHosts = map[string]bool{
	"login.microsoftonline.com":        true,
	"login.microsoft.com":              true,
	"login.microsoftonline.us":         true,
	"login.partner.microsoftonline.cn": true,
	"login.chinacloudapi.cn":           true,
}

// tenantIDPattern is a tenant's ID, the Directory (tenant) ID Entra shows.
var tenantIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// errNoTenant is the refusal of a Microsoft provider that names no tenant.
var errNoTenant = fmt.Errorf("%w: a Microsoft provider names its tenant: the Issuer URL is "+
	"https://login.microsoftonline.com/<Directory (tenant) ID>/v2.0, and the authorization and token URLs, "+
	"when given, name the same tenant. Without it any Microsoft tenant signs in, with an email its own administrator typed",
	idp.ErrInvalidConfig)

// microsoftTenantRefusal refuses a Microsoft provider whose issuer does not
// name its tenant by ID, or whose sign-in names another: only that tenant's ID
// tokens verify. A provider elsewhere is not held to it.
func microsoftTenantRefusal(cfg *idp.OAuth2Config) error {
	if cfg.Preset != "microsoft" && !atMicrosoft(cfg.AuthURL) && !atMicrosoft(cfg.TokenURL) && !atMicrosoft(cfg.Issuer) {
		return nil
	}
	tenant := microsoftTenant(cfg.Issuer)
	issuer, err := url.Parse(cfg.Issuer)
	if err != nil || !tenantIDPattern.MatchString(tenant) || issuer.Path != "/"+tenant+"/v2.0" {
		return errNoTenant
	}
	for _, endpoint := range []string{cfg.AuthURL, cfg.TokenURL} {
		if endpoint != "" && microsoftTenant(endpoint) != tenant {
			return errNoTenant
		}
	}
	return nil
}

// atMicrosoft reports whether raw is a URL of Microsoft's sign-in.
func atMicrosoft(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && microsoftSignInHosts[strings.ToLower(parsed.Hostname())]
}

// tenantEndpoint is the OAuth endpoint of the tenant an issuer names, at the
// issuer's host: authorize or token.
func tenantEndpoint(issuer, endpoint string) string {
	parsed, err := url.Parse(issuer)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host + "/" + microsoftTenant(issuer) + "/oauth2/v2.0/" + endpoint
}

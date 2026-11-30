package bucket

import (
	"encoding/xml"
	"errors"
)

// The CORS configurations S3 refuses.
var (
	ErrCORSNoRules  = errors.New("CORS configuration must contain at least one rule")
	ErrCORSNoOrigin = errors.New("each CORS rule must have at least one AllowedOrigin")
	ErrCORSNoMethod = errors.New("each CORS rule must have at least one AllowedMethod")
)

// CORSConfigurationXML is a bucket's CORS configuration as S3 writes it.
type CORSConfigurationXML struct {
	XMLName   xml.Name      `xml:"CORSConfiguration"`
	CORSRules []CORSRuleXML `xml:"CORSRule"`
}

// CORSRuleXML is one rule of a CORS configuration.
type CORSRuleXML struct {
	ID             string   `xml:"ID,omitempty"`
	AllowedHeaders []string `xml:"AllowedHeader,omitempty"`
	AllowedMethods []string `xml:"AllowedMethod"`
	AllowedOrigins []string `xml:"AllowedOrigin"`
	ExposeHeaders  []string `xml:"ExposeHeader,omitempty"`
	MaxAgeSeconds  int      `xml:"MaxAgeSeconds,omitempty"`
}

// CORSFromXML is the configuration a document sets: at least one rule, each
// with an origin and a method.
func CORSFromXML(doc *CORSConfigurationXML) (*CORSConfig, error) {
	if len(doc.CORSRules) == 0 {
		return nil, ErrCORSNoRules
	}
	config := &CORSConfig{CORSRules: make([]CORSRule, len(doc.CORSRules))}
	for i, rule := range doc.CORSRules {
		switch {
		case len(rule.AllowedOrigins) == 0:
			return nil, ErrCORSNoOrigin
		case len(rule.AllowedMethods) == 0:
			return nil, ErrCORSNoMethod
		}
		config.CORSRules[i] = CORSRule{
			ID:             rule.ID,
			AllowedOrigins: rule.AllowedOrigins,
			AllowedMethods: rule.AllowedMethods,
			AllowedHeaders: rule.AllowedHeaders,
			ExposeHeaders:  rule.ExposeHeaders,
		}
		if rule.MaxAgeSeconds > 0 {
			maxAge := rule.MaxAgeSeconds
			config.CORSRules[i].MaxAgeSeconds = &maxAge
		}
	}
	return config, nil
}

// CORSToXML is the document of a configuration; of none, a configuration
// without rules.
func CORSToXML(config *CORSConfig) CORSConfigurationXML {
	var doc CORSConfigurationXML
	if config == nil {
		return doc
	}
	for _, rule := range config.CORSRules {
		xmlRule := CORSRuleXML{
			ID:             rule.ID,
			AllowedOrigins: rule.AllowedOrigins,
			AllowedMethods: rule.AllowedMethods,
			AllowedHeaders: rule.AllowedHeaders,
			ExposeHeaders:  rule.ExposeHeaders,
		}
		if rule.MaxAgeSeconds != nil {
			xmlRule.MaxAgeSeconds = *rule.MaxAgeSeconds
		}
		doc.CORSRules = append(doc.CORSRules, xmlRule)
	}
	return doc
}

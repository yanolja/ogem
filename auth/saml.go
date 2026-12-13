package auth

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	// #nosec G505 -- SHA1 is required for legacy SAML 2.0 XMLDSig verification
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	samlNSProtocol  = "urn:oasis:names:tc:SAML:2.0:protocol"
	samlNSAssertion = "urn:oasis:names:tc:SAML:2.0:assertion"
	samlNSMetadata  = "urn:oasis:names:tc:SAML:2.0:metadata"
	xmlDSigNS       = "http://www.w3.org/2000/09/xmldsig#"
	xmlExcC14NNS    = "http://www.w3.org/2001/10/xml-exc-c14n#"
	xmlNamespaceURI = "http://www.w3.org/XML/1998/namespace"

	samlStatusSuccess    = "urn:oasis:names:tc:SAML:2.0:status:Success"
	samlBindingHTTPPost  = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"
	samlNameIDEmail      = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	samlTransformEnvelop = "http://www.w3.org/2000/09/xmldsig#enveloped-signature"

	c14nExc            = "http://www.w3.org/2001/10/xml-exc-c14n#"
	c14nExcComments    = "http://www.w3.org/2001/10/xml-exc-c14n#WithComments"
	c14nInc            = "http://www.w3.org/TR/2001/REC-xml-c14n-20010315"
	c14nIncComments    = "http://www.w3.org/TR/2001/REC-xml-c14n-20010315#WithComments"
	c14nIncAlt         = "http://www.w3.org/2001/10/xml-c14n#"
	c14nIncAltComments = "http://www.w3.org/2001/10/xml-c14n#WithComments"

	sigAlgRSASHA256   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
	sigAlgRSASHA384   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha384"
	sigAlgRSASHA512   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha512"
	sigAlgRSASHA1     = "http://www.w3.org/2000/09/xmldsig#rsa-sha1"
	sigAlgECDSASHA256 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha256"
	sigAlgECDSASHA384 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha384"
	sigAlgECDSASHA512 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha512"

	digestAlgSHA256 = "http://www.w3.org/2001/04/xmlenc#sha256"
	digestAlgSHA384 = "http://www.w3.org/2001/04/xmldsig-more#sha384"
	digestAlgSHA512 = "http://www.w3.org/2001/04/xmlenc#sha512"
	digestAlgSHA1   = "http://www.w3.org/2000/09/xmldsig#sha1"

	defaultSAMLProviderName   = "SAML SSO"
	defaultSAMLClockSkew      = 2 * time.Minute
	defaultSAMLSessionTTL     = 8 * time.Hour
	defaultSAMLPendingTTL     = 10 * time.Minute
	maxSAMLPendingRequests    = 10000
	maxSAMLReplayCacheEntries = 50000
	maxSAMLResponseXMLBytes   = 2 << 20 // 2 MiB
	maxSAMLXMLDepth           = 64
	maxSAMLXMLNodes           = 10000
)

// SAMLConfig configures the pure-stdlib SAML 2.0 Service Provider.
type SAMLConfig struct {
	Enabled          bool              `yaml:"enabled" json:"enabled"`
	ProviderName     string            `yaml:"provider_name,omitempty" json:"provider_name,omitempty"`
	EntityID         string            `yaml:"entity_id" json:"entity_id"`
	ACSURL           string            `yaml:"acs_url" json:"acs_url"`
	IdPSSOURL        string            `yaml:"idp_sso_url" json:"idp_sso_url"`
	IdPEntityID      string            `yaml:"idp_entity_id,omitempty" json:"idp_entity_id,omitempty"`
	IdPCertPEM       string            `yaml:"idp_cert_pem" json:"-"`
	AllowedDomains   []string          `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	AllowedOrgs      []string          `yaml:"allowed_orgs,omitempty" json:"allowed_orgs,omitempty"`
	GroupRoleMapping map[string]string `yaml:"group_role_mapping,omitempty" json:"group_role_mapping,omitempty"`
	AdminEmails      []string          `yaml:"admin_emails,omitempty" json:"admin_emails,omitempty"`
	AttrEmail        string            `yaml:"attr_email,omitempty" json:"attr_email,omitempty"`
	AttrName         string            `yaml:"attr_name,omitempty" json:"attr_name,omitempty"`
	AttrGroups       string            `yaml:"attr_groups,omitempty" json:"attr_groups,omitempty"`
	AttrOrg          string            `yaml:"attr_org,omitempty" json:"attr_org,omitempty"`
	ClockSkew        time.Duration     `yaml:"clock_skew,omitempty" json:"clock_skew,omitempty"`
	SessionTTL       time.Duration     `yaml:"session_ttl,omitempty" json:"session_ttl,omitempty"`
	SessionSecret    string            `yaml:"session_secret,omitempty" json:"-"`
	Now              func() time.Time  `yaml:"-" json:"-"`
}

// SAMLIdentity holds the cryptographically verified SAML 2.0 user identity and mapped RBAC role.
type SAMLIdentity struct {
	NameID       string              `json:"name_id"`
	AssertionID  string              `json:"assertion_id"`
	SessionIndex string              `json:"session_index,omitempty"`
	Issuer       string              `json:"issuer,omitempty"`
	Email        string              `json:"email,omitempty"`
	Name         string              `json:"name,omitempty"`
	Groups       []string            `json:"groups,omitempty"`
	OrgID        string              `json:"org_id,omitempty"`
	Role         string              `json:"role"`
	RelayState   string              `json:"relay_state,omitempty"`
	ExpiresAt    time.Time           `json:"expires_at"`
	Attributes   map[string][]string `json:"attributes,omitempty"`
}

// SAMLServiceProvider implements SAML 2.0 Service Provider metadata generation,
// HTTP-Redirect AuthnRequest initiation, and hardened XMLDSig/XSW/XXE-protected
// Response and Assertion validation using only the Go standard library.
type SAMLServiceProvider struct {
	cfg              SAMLConfig
	providerName     string
	entityID         string
	acsURL           string
	idpSSOURL        string
	idpEntityID      string
	idpCerts         []*x509.Certificate
	allowedDomains   map[string]struct{}
	allowedOrgs      map[string]struct{}
	groupRoleMapping map[string]RBACRole
	adminEmails      []string
	rbacPolicy       *RBACPolicy
	clockSkew        time.Duration
	sessionTTL       time.Duration
	now              func() time.Time

	pendingMu       sync.Mutex
	pendingRequests map[string]time.Time

	replayMu    sync.Mutex
	replayCache map[string]time.Time
}

// NewSAMLServiceProvider validates cfg, parses IdP X.509 certificates, and returns
// a ready-to-use SAMLServiceProvider.
func NewSAMLServiceProvider(cfg SAMLConfig) (*SAMLServiceProvider, error) {
	entityID := strings.TrimSpace(cfg.EntityID)
	if entityID == "" {
		return nil, errors.New("saml: entity_id is required")
	}
	acsURL := strings.TrimSpace(cfg.ACSURL)
	if err := validateHTTPURL(acsURL); err != nil {
		return nil, fmt.Errorf("saml: invalid acs_url: %w", err)
	}
	idpSSOURL := strings.TrimSpace(cfg.IdPSSOURL)
	if err := validateHTTPURL(idpSSOURL); err != nil {
		return nil, fmt.Errorf("saml: invalid idp_sso_url: %w", err)
	}

	certs, err := parseSAMLCertificatesPEM(cfg.IdPCertPEM)
	if err != nil {
		return nil, fmt.Errorf("saml: invalid idp_cert_pem: %w", err)
	}

	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" {
		providerName = defaultSAMLProviderName
	}
	clockSkew := cfg.ClockSkew
	if clockSkew <= 0 {
		clockSkew = defaultSAMLClockSkew
	}
	sessionTTL := cfg.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = defaultSAMLSessionTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	allowedDomains := normalizeDomainSet(cfg.AllowedDomains)
	var allowedOrgs map[string]struct{}
	if cleanedOrgs := cleanNonEmptyStrings(cfg.AllowedOrgs); len(cleanedOrgs) > 0 {
		allowedOrgs = make(map[string]struct{}, len(cleanedOrgs))
		for _, o := range cleanedOrgs {
			allowedOrgs[o] = struct{}{}
		}
	}

	var groupRoleMapping map[string]RBACRole
	if len(cfg.GroupRoleMapping) > 0 {
		groupRoleMapping = make(map[string]RBACRole, len(cfg.GroupRoleMapping))
		for grp, rawRole := range cfg.GroupRoleMapping {
			g := strings.TrimSpace(grp)
			if g == "" {
				continue
			}
			if role, ok := ParseRBACRole(rawRole); ok {
				groupRoleMapping[g] = role
			}
		}
	}

	return &SAMLServiceProvider{
		cfg:              cfg,
		providerName:     providerName,
		entityID:         entityID,
		acsURL:           acsURL,
		idpSSOURL:        idpSSOURL,
		idpEntityID:      strings.TrimSpace(cfg.IdPEntityID),
		idpCerts:         certs,
		allowedDomains:   allowedDomains,
		allowedOrgs:      allowedOrgs,
		groupRoleMapping: groupRoleMapping,
		adminEmails:      cleanNonEmptyStrings(cfg.AdminEmails),
		rbacPolicy:       NewDefaultRBACPolicy(),
		clockSkew:        clockSkew,
		sessionTTL:       sessionTTL,
		now:              nowFn,
		pendingRequests:  make(map[string]time.Time),
		replayCache:      make(map[string]time.Time),
	}, nil
}

// ProviderName returns the human-readable SAML provider display name.
func (sp *SAMLServiceProvider) ProviderName() string {
	if sp == nil || sp.providerName == "" {
		return defaultSAMLProviderName
	}
	return sp.providerName
}

// SessionTTL returns the configured SAML session lifetime.
func (sp *SAMLServiceProvider) SessionTTL() time.Duration {
	if sp == nil || sp.sessionTTL <= 0 {
		return defaultSAMLSessionTTL
	}
	return sp.sessionTTL
}

// MetadataXML generates SAML 2.0 SP Metadata XML containing EntityDescriptor,
// SPSSODescriptor, and AssertionConsumerService.
func (sp *SAMLServiceProvider) MetadataXML() ([]byte, error) {
	if sp == nil {
		return nil, errors.New("saml: service provider is not initialized")
	}

	type mdACS struct {
		XMLName   xml.Name `xml:"md:AssertionConsumerService"`
		Binding   string   `xml:"Binding,attr"`
		Location  string   `xml:"Location,attr"`
		Index     int      `xml:"index,attr"`
		IsDefault bool     `xml:"isDefault,attr"`
	}
	type mdSPSSODescriptor struct {
		XMLName                    xml.Name `xml:"md:SPSSODescriptor"`
		AuthnRequestsSigned        bool     `xml:"AuthnRequestsSigned,attr"`
		WantAssertionsSigned       bool     `xml:"WantAssertionsSigned,attr"`
		ProtocolSupportEnumeration string   `xml:"protocolSupportEnumeration,attr"`
		NameIDFormat               string   `xml:"md:NameIDFormat"`
		ACS                        mdACS
	}
	type mdEntityDescriptor struct {
		XMLName  xml.Name `xml:"md:EntityDescriptor"`
		XmlnsMD  string   `xml:"xmlns:md,attr"`
		EntityID string   `xml:"entityID,attr"`
		SP       mdSPSSODescriptor
	}

	doc := mdEntityDescriptor{
		XmlnsMD:  samlNSMetadata,
		EntityID: sp.entityID,
		SP: mdSPSSODescriptor{
			AuthnRequestsSigned:        false,
			WantAssertionsSigned:       true,
			ProtocolSupportEnumeration: samlNSProtocol,
			NameIDFormat:               samlNameIDEmail,
			ACS: mdACS{
				Binding:   samlBindingHTTPPost,
				Location:  sp.acsURL,
				Index:     0,
				IsDefault: true,
			},
		},
	}

	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("saml: marshal metadata xml: %w", err)
	}
	return append([]byte(xml.Header), body...), nil
}

// BuildAuthnRequest builds a SAML 2.0 HTTP-Redirect AuthnRequest URL (DEFLATE + base64 + URL query),
// records the generated request ID with a 10-minute TTL for InResponseTo validation, and returns
// the IdP redirect URL and request ID.
func (sp *SAMLServiceProvider) BuildAuthnRequest(relayState string) (redirectURL string, requestID string, err error) {
	if sp == nil {
		return "", "", errors.New("saml: service provider is not initialized")
	}

	idBytes := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, idBytes); err != nil {
		return "", "", fmt.Errorf("saml: generate authn request id: %w", err)
	}
	requestID = "id-" + hex.EncodeToString(idBytes)
	now := sp.now().UTC()

	type samlNameIDPolicy struct {
		XMLName     xml.Name `xml:"samlp:NameIDPolicy"`
		Format      string   `xml:"Format,attr"`
		AllowCreate bool     `xml:"AllowCreate,attr"`
	}
	type samlAuthnRequest struct {
		XMLName                     xml.Name         `xml:"samlp:AuthnRequest"`
		XmlnsSAMLP                  string           `xml:"xmlns:samlp,attr"`
		XmlnsSAML                   string           `xml:"xmlns:saml,attr"`
		ID                          string           `xml:"ID,attr"`
		Version                     string           `xml:"Version,attr"`
		IssueInstant                string           `xml:"IssueInstant,attr"`
		Destination                 string           `xml:"Destination,attr"`
		ProtocolBinding             string           `xml:"ProtocolBinding,attr"`
		AssertionConsumerServiceURL string           `xml:"AssertionConsumerServiceURL,attr"`
		Issuer                      string           `xml:"saml:Issuer"`
		NameIDPolicy                samlNameIDPolicy `xml:"samlp:NameIDPolicy"`
	}

	reqDoc := samlAuthnRequest{
		XmlnsSAMLP:                  samlNSProtocol,
		XmlnsSAML:                   samlNSAssertion,
		ID:                          requestID,
		Version:                     "2.0",
		IssueInstant:                now.Format(time.RFC3339),
		Destination:                 sp.idpSSOURL,
		ProtocolBinding:             samlBindingHTTPPost,
		AssertionConsumerServiceURL: sp.acsURL,
		Issuer:                      sp.entityID,
		NameIDPolicy: samlNameIDPolicy{
			Format:      samlNameIDEmail,
			AllowCreate: true,
		},
	}

	rawXML, err := xml.Marshal(reqDoc)
	if err != nil {
		return "", "", fmt.Errorf("saml: marshal authn request: %w", err)
	}

	var deflated bytes.Buffer
	fw, err := flate.NewWriter(&deflated, flate.DefaultCompression)
	if err != nil {
		return "", "", fmt.Errorf("saml: create deflate writer: %w", err)
	}
	if _, err := fw.Write(rawXML); err != nil {
		_ = fw.Close()
		return "", "", fmt.Errorf("saml: deflate authn request: %w", err)
	}
	if err := fw.Close(); err != nil {
		return "", "", fmt.Errorf("saml: close deflate writer: %w", err)
	}

	parsedSSO, err := url.Parse(sp.idpSSOURL)
	if err != nil {
		return "", "", fmt.Errorf("saml: parse idp_sso_url: %w", err)
	}
	q := parsedSSO.Query()
	q.Set("SAMLRequest", base64.StdEncoding.EncodeToString(deflated.Bytes()))
	if trimmedRelay := strings.TrimSpace(relayState); trimmedRelay != "" {
		q.Set("RelayState", trimmedRelay)
	}
	parsedSSO.RawQuery = q.Encode()

	sp.recordPendingRequest(requestID, now)
	return parsedSSO.String(), requestID, nil
}

// ValidateResponse validates a base64-encoded SAML 2.0 Response from an HTTP-POST ACS callback.
// It defends against XXE/DTD injection, XML Signature Wrapping (XSW), tampered digests/signatures,
// expired or not-yet-valid assertions, wrong audience/destination, invalid InResponseTo,
// assertion replay, and disallowed domains/organizations.
func (sp *SAMLServiceProvider) ValidateResponse(samlResponseB64, relayState string) (*SAMLIdentity, error) {
	if sp == nil {
		return nil, errors.New("saml: service provider is not initialized")
	}

	cleanedB64 := stripWhitespace(samlResponseB64)
	if cleanedB64 == "" {
		return nil, errors.New("saml: empty SAMLResponse")
	}
	if base64.StdEncoding.DecodedLen(len(cleanedB64)) > maxSAMLResponseXMLBytes {
		return nil, errors.New("saml: SAMLResponse exceeds maximum allowed size")
	}

	rawXML, err := base64.StdEncoding.DecodeString(cleanedB64)
	if err != nil {
		return nil, fmt.Errorf("saml: decode SAMLResponse base64: %w", err)
	}
	if len(rawXML) == 0 || len(rawXML) > maxSAMLResponseXMLBytes {
		return nil, errors.New("saml: invalid SAMLResponse XML size")
	}

	// XXE/DTD defense before parsing.
	if err := rejectXMLDangerousConstructs(rawXML); err != nil {
		return nil, err
	}

	root, idIndex, err := parseStrictXMLDOM(rawXML)
	if err != nil {
		return nil, fmt.Errorf("saml: parse response XML: %w", err)
	}

	if root.NamespaceURI != samlNSProtocol || root.Local != "Response" {
		return nil, fmt.Errorf("saml: unexpected root element {%s}%s", root.NamespaceURI, root.Local)
	}

	// Verify Destination matches configured ACS URL.
	destination := strings.TrimSpace(root.attrValue("Destination"))
	if destination == "" || destination != sp.acsURL {
		return nil, fmt.Errorf("saml: destination %q does not match ACS URL %q", destination, sp.acsURL)
	}

	// Verify StatusCode == Success.
	statusNode := root.findDirectChild(samlNSProtocol, "Status")
	if statusNode == nil {
		return nil, errors.New("saml: response missing Status element")
	}
	statusCodeNode := statusNode.findDirectChild(samlNSProtocol, "StatusCode")
	if statusCodeNode == nil {
		return nil, errors.New("saml: response missing StatusCode element")
	}
	statusValue := strings.TrimSpace(statusCodeNode.attrValue("Value"))
	if statusValue != samlStatusSuccess {
		return nil, fmt.Errorf("saml: response status is %q (expected Success)", statusValue)
	}

	// XSW defense: require exactly ONE direct-child Assertion under the root Response.
	// Never search recursively for assertions hidden inside Extensions, Advice, or other elements.
	directAssertions := root.findDirectChildren(samlNSAssertion, "Assertion")
	if len(directAssertions) == 0 {
		return nil, errors.New("saml: response contains no direct Assertion")
	}
	if len(directAssertions) > 1 {
		return nil, errors.New("saml: response contains multiple Assertion elements (rejected for XSW protection)")
	}
	assertion := directAssertions[0]

	// Locate direct-child XMLDSig signatures on Response and/or Assertion.
	respSigs := root.findDirectChildren(xmlDSigNS, "Signature")
	assertSigs := assertion.findDirectChildren(xmlDSigNS, "Signature")
	if len(respSigs) > 1 || len(assertSigs) > 1 {
		return nil, errors.New("saml: multiple Signature elements on the same node are not permitted")
	}
	if len(respSigs) == 0 && len(assertSigs) == 0 {
		return nil, errors.New("saml: response and assertion are unsigned")
	}

	responseSigned := false
	if len(respSigs) == 1 {
		if err := sp.verifyXMLSignature(respSigs[0], root, idIndex, true); err != nil {
			return nil, fmt.Errorf("saml: response signature verification failed: %w", err)
		}
		responseSigned = true
	}

	assertionSigned := false
	if len(assertSigs) == 1 {
		if err := sp.verifyXMLSignature(assertSigs[0], assertion, idIndex, false); err != nil {
			return nil, fmt.Errorf("saml: assertion signature verification failed: %w", err)
		}
		assertionSigned = true
	}

	if !responseSigned && !assertionSigned {
		return nil, errors.New("saml: no valid XML signature found")
	}

	// Verify Issuer if configured.
	respIssuer := strings.TrimSpace(root.directChildText(samlNSAssertion, "Issuer"))
	assertIssuer := strings.TrimSpace(assertion.directChildText(samlNSAssertion, "Issuer"))
	issuer := assertIssuer
	if issuer == "" {
		issuer = respIssuer
	}
	if sp.idpEntityID != "" {
		if respIssuer != "" && respIssuer != sp.idpEntityID {
			return nil, fmt.Errorf("saml: response issuer %q does not match expected IdP %q", respIssuer, sp.idpEntityID)
		}
		if assertIssuer != "" && assertIssuer != sp.idpEntityID {
			return nil, fmt.Errorf("saml: assertion issuer %q does not match expected IdP %q", assertIssuer, sp.idpEntityID)
		}
		if issuer == "" {
			return nil, errors.New("saml: assertion missing Issuer")
		}
	}

	now := sp.now().UTC()

	// Verify Subject, NameID, and SubjectConfirmationData (Recipient, NotOnOrAfter, InResponseTo).
	subjectNode := assertion.findDirectChild(samlNSAssertion, "Subject")
	if subjectNode == nil {
		return nil, errors.New("saml: assertion missing Subject")
	}
	nameIDNode := subjectNode.findDirectChild(samlNSAssertion, "NameID")
	nameID := ""
	if nameIDNode != nil {
		nameID = strings.TrimSpace(nameIDNode.textContent())
	}

	respInResponseTo := strings.TrimSpace(root.attrValue("InResponseTo"))
	var subjInResponseTo string
	var subjNotOnOrAfter time.Time
	for _, sc := range subjectNode.findDirectChildren(samlNSAssertion, "SubjectConfirmation") {
		scd := sc.findDirectChild(samlNSAssertion, "SubjectConfirmationData")
		if scd == nil {
			continue
		}
		if recip := strings.TrimSpace(scd.attrValue("Recipient")); recip != "" && recip != sp.acsURL {
			return nil, fmt.Errorf("saml: SubjectConfirmationData Recipient %q does not match ACS URL %q", recip, sp.acsURL)
		}
		if irt := strings.TrimSpace(scd.attrValue("InResponseTo")); irt != "" {
			if subjInResponseTo != "" && subjInResponseTo != irt {
				return nil, errors.New("saml: conflicting SubjectConfirmationData InResponseTo values")
			}
			subjInResponseTo = irt
		}
		if nooaStr := strings.TrimSpace(scd.attrValue("NotOnOrAfter")); nooaStr != "" {
			parsed, err := parseSAMLTime(nooaStr)
			if err != nil {
				return nil, fmt.Errorf("saml: invalid SubjectConfirmationData NotOnOrAfter: %w", err)
			}
			if !now.Add(-sp.clockSkew).Before(parsed) {
				return nil, errors.New("saml: SubjectConfirmationData expired")
			}
			subjNotOnOrAfter = parsed
		}
	}

	if respInResponseTo != "" && subjInResponseTo != "" && respInResponseTo != subjInResponseTo {
		return nil, errors.New("saml: Response InResponseTo does not match SubjectConfirmationData InResponseTo")
	}
	effectiveInResponseTo := respInResponseTo
	if effectiveInResponseTo == "" {
		effectiveInResponseTo = subjInResponseTo
	}

	// Verify Conditions: NotBefore, NotOnOrAfter, AudienceRestriction.
	conditionsNode := assertion.findDirectChild(samlNSAssertion, "Conditions")
	if conditionsNode == nil {
		return nil, errors.New("saml: assertion missing Conditions")
	}
	if nbStr := strings.TrimSpace(conditionsNode.attrValue("NotBefore")); nbStr != "" {
		notBefore, err := parseSAMLTime(nbStr)
		if err != nil {
			return nil, fmt.Errorf("saml: invalid Conditions NotBefore: %w", err)
		}
		if now.Add(sp.clockSkew).Before(notBefore) {
			return nil, errors.New("saml: assertion is not yet valid (NotBefore)")
		}
	}

	var condNotOnOrAfter time.Time
	if nooaStr := strings.TrimSpace(conditionsNode.attrValue("NotOnOrAfter")); nooaStr != "" {
		parsed, err := parseSAMLTime(nooaStr)
		if err != nil {
			return nil, fmt.Errorf("saml: invalid Conditions NotOnOrAfter: %w", err)
		}
		if !now.Add(-sp.clockSkew).Before(parsed) {
			return nil, errors.New("saml: assertion expired (NotOnOrAfter)")
		}
		condNotOnOrAfter = parsed
	}
	if condNotOnOrAfter.IsZero() && subjNotOnOrAfter.IsZero() {
		return nil, errors.New("saml: assertion missing NotOnOrAfter expiration")
	}

	audRestrictions := conditionsNode.findDirectChildren(samlNSAssertion, "AudienceRestriction")
	if len(audRestrictions) == 0 {
		return nil, errors.New("saml: assertion missing AudienceRestriction")
	}
	for _, ar := range audRestrictions {
		matched := false
		for _, audNode := range ar.findDirectChildren(samlNSAssertion, "Audience") {
			if strings.TrimSpace(audNode.textContent()) == sp.entityID {
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("saml: assertion AudienceRestriction does not include %q", sp.entityID)
		}
	}

	// Verify InResponseTo (when present or when pending AuthnRequests exist).
	if err := sp.verifyAndConsumeInResponseTo(effectiveInResponseTo, now); err != nil {
		return nil, err
	}

	// Verify Assertion ID replay cache.
	assertionID := strings.TrimSpace(assertion.attrValue("ID"))
	if assertionID == "" {
		return nil, errors.New("saml: assertion missing ID attribute")
	}
	replayUntil := condNotOnOrAfter
	if replayUntil.IsZero() || (!subjNotOnOrAfter.IsZero() && subjNotOnOrAfter.After(replayUntil)) {
		replayUntil = subjNotOnOrAfter
	}
	replayUntil = replayUntil.Add(sp.clockSkew)
	if minReplay := now.Add(defaultSAMLPendingTTL); replayUntil.Before(minReplay) {
		replayUntil = minReplay
	}
	if !sp.claimAssertionID(assertionID, now, replayUntil) {
		return nil, fmt.Errorf("saml: assertion %q has already been replayed", assertionID)
	}

	// Extract SessionIndex from AuthnStatement if present.
	sessionIndex := ""
	if authnStmt := assertion.findDirectChild(samlNSAssertion, "AuthnStatement"); authnStmt != nil {
		sessionIndex = strings.TrimSpace(authnStmt.attrValue("SessionIndex"))
	}

	// Extract attributes from verified Assertion only.
	attrs, attrsByLower := extractSAMLAttributes(assertion)
	email := sp.extractEmail(attrsByLower, nameID)
	displayName := sp.extractDisplayName(attrsByLower, email, nameID)
	groups := sp.extractGroups(attrsByLower)
	orgID := sp.extractOrg(attrsByLower)

	if len(sp.allowedDomains) > 0 {
		if !isDomainAllowed(email, sp.allowedDomains) {
			return nil, fmt.Errorf("saml: email domain for %q is not allowed", email)
		}
	}
	if len(sp.allowedOrgs) > 0 {
		if orgID == "" {
			return nil, errors.New("saml: organization attribute is required by allowed_orgs policy")
		}
		if _, ok := sp.allowedOrgs[orgID]; !ok {
			return nil, fmt.Errorf("saml: organization %q is not allowed", orgID)
		}
	}

	role := sp.rbacPolicy.MapOIDCGroupsToRole(groups, nil, email, sp.groupRoleMapping, sp.adminEmails)

	return &SAMLIdentity{
		NameID:       nameID,
		AssertionID:  assertionID,
		SessionIndex: sessionIndex,
		Issuer:       issuer,
		Email:        email,
		Name:         displayName,
		Groups:       groups,
		OrgID:        orgID,
		Role:         string(role),
		RelayState:   strings.TrimSpace(relayState),
		ExpiresAt:    now.Add(sp.sessionTTL),
		Attributes:   attrs,
	}, nil
}

// --- Pending Request & Replay Caches ---

func (sp *SAMLServiceProvider) recordPendingRequest(reqID string, now time.Time) {
	sp.pendingMu.Lock()
	defer sp.pendingMu.Unlock()

	for id, exp := range sp.pendingRequests {
		if now.After(exp) {
			delete(sp.pendingRequests, id)
		}
	}
	for len(sp.pendingRequests) >= maxSAMLPendingRequests {
		var oldestID string
		var oldestExp time.Time
		for id, exp := range sp.pendingRequests {
			if oldestID == "" || exp.Before(oldestExp) {
				oldestID = id
				oldestExp = exp
			}
		}
		if oldestID == "" {
			break
		}
		delete(sp.pendingRequests, oldestID)
	}
	sp.pendingRequests[reqID] = now.Add(defaultSAMLPendingTTL)
}

func (sp *SAMLServiceProvider) verifyAndConsumeInResponseTo(inResponseTo string, now time.Time) error {
	sp.pendingMu.Lock()
	defer sp.pendingMu.Unlock()

	for id, exp := range sp.pendingRequests {
		if now.After(exp) {
			delete(sp.pendingRequests, id)
		}
	}

	if inResponseTo == "" {
		if len(sp.pendingRequests) > 0 {
			return errors.New("saml: missing InResponseTo for pending AuthnRequest")
		}
		return nil
	}

	exp, exists := sp.pendingRequests[inResponseTo]
	if !exists || now.After(exp) {
		delete(sp.pendingRequests, inResponseTo)
		return fmt.Errorf("saml: unknown or expired InResponseTo %q", inResponseTo)
	}
	delete(sp.pendingRequests, inResponseTo)
	return nil
}

func (sp *SAMLServiceProvider) claimAssertionID(assertionID string, now, retainUntil time.Time) bool {
	sp.replayMu.Lock()
	defer sp.replayMu.Unlock()

	for id, exp := range sp.replayCache {
		if now.After(exp) {
			delete(sp.replayCache, id)
		}
	}
	if exp, seen := sp.replayCache[assertionID]; seen && !now.After(exp) {
		return false
	}
	for len(sp.replayCache) >= maxSAMLReplayCacheEntries {
		var oldestID string
		var oldestExp time.Time
		for id, exp := range sp.replayCache {
			if oldestID == "" || exp.Before(oldestExp) {
				oldestID = id
				oldestExp = exp
			}
		}
		if oldestID == "" {
			break
		}
		delete(sp.replayCache, oldestID)
	}
	sp.replayCache[assertionID] = retainUntil
	return true
}

// --- Attribute Extraction ---

func extractSAMLAttributes(assertion *xmlNode) (map[string][]string, map[string][]string) {
	attrs := make(map[string][]string)
	byLower := make(map[string][]string)

	addValues := func(key string, vals []string) {
		k := strings.TrimSpace(key)
		if k == "" || len(vals) == 0 {
			return
		}
		attrs[k] = append(attrs[k], vals...)
		lk := strings.ToLower(k)
		byLower[lk] = append(byLower[lk], vals...)
	}

	for _, stmt := range assertion.findDirectChildren(samlNSAssertion, "AttributeStatement") {
		for _, attrNode := range stmt.findDirectChildren(samlNSAssertion, "Attribute") {
			name := strings.TrimSpace(attrNode.attrValue("Name"))
			friendly := strings.TrimSpace(attrNode.attrValue("FriendlyName"))
			var vals []string
			for _, valNode := range attrNode.findDirectChildren(samlNSAssertion, "AttributeValue") {
				v := strings.TrimSpace(valNode.textContent())
				if v != "" {
					vals = append(vals, v)
				}
			}
			if len(vals) == 0 {
				continue
			}
			addValues(name, vals)
			if friendly != "" && !strings.EqualFold(friendly, name) {
				addValues(friendly, vals)
			}
		}
	}
	return attrs, byLower
}

func firstSAMLAttr(byLower map[string][]string, candidates ...string) string {
	for _, key := range candidates {
		k := strings.ToLower(strings.TrimSpace(key))
		if k == "" {
			continue
		}
		if vals := byLower[k]; len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
	}
	return ""
}

func allSAMLAttrs(byLower map[string][]string, candidates ...string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, key := range candidates {
		k := strings.ToLower(strings.TrimSpace(key))
		if k == "" {
			continue
		}
		for _, v := range byLower[k] {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			if _, dup := seen[trimmed]; dup {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func (sp *SAMLServiceProvider) extractEmail(byLower map[string][]string, nameID string) string {
	email := firstSAMLAttr(
		byLower,
		sp.cfg.AttrEmail,
		"email",
		"mail",
		"emailaddress",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
		"urn:oid:0.9.2342.19200300.100.1.3",
	)
	if email == "" && strings.Contains(nameID, "@") {
		email = nameID
	}
	return strings.ToLower(strings.TrimSpace(email))
}

func (sp *SAMLServiceProvider) extractDisplayName(byLower map[string][]string, email, nameID string) string {
	if name := firstSAMLAttr(
		byLower,
		sp.cfg.AttrName,
		"displayname",
		"name",
		"cn",
		"fullname",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name",
		"http://schemas.microsoft.com/identity/claims/displayname",
		"urn:oid:2.16.840.1.113730.3.1.241",
		"urn:oid:2.5.4.3",
	); name != "" {
		return name
	}

	given := firstSAMLAttr(
		byLower,
		"givenname",
		"firstName",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/givenname",
		"urn:oid:2.5.4.42",
	)
	surname := firstSAMLAttr(
		byLower,
		"surname",
		"sn",
		"lastName",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/surname",
		"urn:oid:2.5.4.4",
	)
	if parts := cleanNonEmptyStrings([]string{given, surname}); len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	if email != "" {
		return email
	}
	return nameID
}

func (sp *SAMLServiceProvider) extractGroups(byLower map[string][]string) []string {
	if custom := strings.TrimSpace(sp.cfg.AttrGroups); custom != "" {
		if vals := allSAMLAttrs(byLower, custom); len(vals) > 0 {
			return vals
		}
	}
	return allSAMLAttrs(
		byLower,
		"groups",
		"group",
		"memberof",
		"roles",
		"role",
		"http://schemas.microsoft.com/ws/2008/06/identity/claims/groups",
		"http://schemas.xmlsoap.org/claims/group",
		"http://schemas.microsoft.com/ws/2008/06/identity/claims/role",
		"urn:oid:1.3.6.1.4.1.5923.1.5.1.1",
	)
}

func (sp *SAMLServiceProvider) extractOrg(byLower map[string][]string) string {
	return firstSAMLAttr(
		byLower,
		sp.cfg.AttrOrg,
		"org",
		"org_id",
		"organization",
		"organization_id",
		"tenant",
		"tenant_id",
		"http://schemas.microsoft.com/identity/claims/tenantid",
		"urn:oid:2.5.4.10",
	)
}

// --- XMLDSig Verification ---

func (sp *SAMLServiceProvider) verifyXMLSignature(
	sigNode *xmlNode,
	expectedTarget *xmlNode,
	idIndex map[string][]*xmlNode,
	allowEmptyURI bool,
) error {
	signedInfo := sigNode.findDirectChild(xmlDSigNS, "SignedInfo")
	if signedInfo == nil {
		return errors.New("missing SignedInfo")
	}
	sigValNode := sigNode.findDirectChild(xmlDSigNS, "SignatureValue")
	if sigValNode == nil {
		return errors.New("missing SignatureValue")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(stripWhitespace(sigValNode.textContent()))
	if err != nil || len(sigBytes) == 0 {
		return errors.New("invalid SignatureValue base64")
	}

	c14nMethodNode := signedInfo.findDirectChild(xmlDSigNS, "CanonicalizationMethod")
	if c14nMethodNode == nil {
		return errors.New("missing CanonicalizationMethod")
	}
	c14nAlg := strings.TrimSpace(c14nMethodNode.attrValue("Algorithm"))
	c14nMode, c14nWithComments, ok := parseC14NAlgorithm(c14nAlg)
	if !ok {
		return fmt.Errorf("unsupported CanonicalizationMethod %q", c14nAlg)
	}
	siInclusivePrefixes := extractInclusivePrefixes(c14nMethodNode)

	sigMethodNode := signedInfo.findDirectChild(xmlDSigNS, "SignatureMethod")
	if sigMethodNode == nil {
		return errors.New("missing SignatureMethod")
	}
	sigAlg := strings.TrimSpace(sigMethodNode.attrValue("Algorithm"))

	refs := signedInfo.findDirectChildren(xmlDSigNS, "Reference")
	if len(refs) != 1 {
		return fmt.Errorf("expected exactly 1 Reference in SignedInfo, got %d", len(refs))
	}
	ref := refs[0]

	refURI := strings.TrimSpace(ref.attrValue("URI"))
	if refURI == "" {
		if !allowEmptyURI {
			return errors.New("empty Reference URI is only permitted on root Response signature")
		}
	} else {
		if !strings.HasPrefix(refURI, "#") || len(refURI) < 2 {
			return fmt.Errorf("unsupported Reference URI %q", refURI)
		}
		targetID := refURI[1:]
		expectedID := strings.TrimSpace(expectedTarget.attrValue("ID"))
		if expectedID == "" || targetID != expectedID {
			return fmt.Errorf("reference URI %q does not match expected target ID %q", refURI, expectedID)
		}
		// Strict XSW defense: reject if targetID appears more than once anywhere in the XML document.
		matches := idIndex[targetID]
		if len(matches) != 1 || matches[0] != expectedTarget {
			return fmt.Errorf("reference ID %q is ambiguous or does not uniquely resolve to target element", targetID)
		}
	}

	// Parse Reference Transforms (must include enveloped-signature and optional c14n; reject XSLT/XPath/unknown).
	refC14NMode := c14nModeExclusive
	refC14NComments := false
	var refInclusivePrefixes []string
	hasEnveloped := false
	if transformsNode := ref.findDirectChild(xmlDSigNS, "Transforms"); transformsNode != nil {
		for _, tr := range transformsNode.findDirectChildren(xmlDSigNS, "Transform") {
			alg := strings.TrimSpace(tr.attrValue("Algorithm"))
			if alg == samlTransformEnvelop {
				hasEnveloped = true
				continue
			}
			if mode, withComments, valid := parseC14NAlgorithm(alg); valid {
				refC14NMode = mode
				refC14NComments = withComments
				refInclusivePrefixes = extractInclusivePrefixes(tr)
				continue
			}
			return fmt.Errorf("unsupported Transform algorithm %q", alg)
		}
	}
	if !hasEnveloped {
		return errors.New("reference missing required enveloped-signature transform")
	}

	// Verify Reference DigestValue over canonicalized expectedTarget (excluding sigNode).
	digestMethodNode := ref.findDirectChild(xmlDSigNS, "DigestMethod")
	if digestMethodNode == nil {
		return errors.New("reference missing DigestMethod")
	}
	digestAlg := strings.TrimSpace(digestMethodNode.attrValue("Algorithm"))
	digestValNode := ref.findDirectChild(xmlDSigNS, "DigestValue")
	if digestValNode == nil {
		return errors.New("reference missing DigestValue")
	}
	expectedDigest, err := base64.StdEncoding.DecodeString(stripWhitespace(digestValNode.textContent()))
	if err != nil || len(expectedDigest) == 0 {
		return errors.New("invalid DigestValue base64")
	}

	canonicalTarget := canonicalizeNode(expectedTarget, sigNode, refC14NMode, refC14NComments, refInclusivePrefixes)
	actualDigest, err := computeXMLDigest(digestAlg, canonicalTarget)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(actualDigest, expectedDigest) != 1 {
		return errors.New("XML digest mismatch")
	}

	// Canonicalize SignedInfo and verify SignatureValue against configured IdP certificate(s).
	canonicalSignedInfo := canonicalizeNode(signedInfo, nil, c14nMode, c14nWithComments, siInclusivePrefixes)
	for _, cert := range sp.idpCerts {
		if verifySignatureWithPublicKey(cert.PublicKey, sigAlg, canonicalSignedInfo, sigBytes) == nil {
			return nil
		}
	}
	return errors.New("XML signature verification failed against all configured IdP certificates")
}

func computeXMLDigest(alg string, data []byte) ([]byte, error) {
	switch alg {
	case digestAlgSHA256:
		sum := sha256.Sum256(data)
		return sum[:], nil
	case digestAlgSHA384:
		sum := sha512.Sum384(data)
		return sum[:], nil
	case digestAlgSHA512:
		sum := sha512.Sum512(data)
		return sum[:], nil
	case digestAlgSHA1:
		// #nosec G401 -- SHA1 digest required for legacy SAML 2.0 XMLDSig verification
		sum := sha1.Sum(data)
		return sum[:], nil
	default:
		return nil, fmt.Errorf("unsupported DigestMethod %q", alg)
	}
}

func verifySignatureWithPublicKey(pub crypto.PublicKey, sigAlg string, payload, sig []byte) error {
	switch sigAlg {
	case sigAlgRSASHA256:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key is not RSA")
		}
		sum := sha256.Sum256(payload)
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, sum[:], sig)

	case sigAlgRSASHA384:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key is not RSA")
		}
		sum := sha512.Sum384(payload)
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA384, sum[:], sig)

	case sigAlgRSASHA512:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key is not RSA")
		}
		sum := sha512.Sum512(payload)
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA512, sum[:], sig)

	case sigAlgRSASHA1:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key is not RSA")
		}
		// #nosec G401 -- RSA-SHA1 required for legacy SAML 2.0 XMLDSig verification
		sum := sha1.Sum(payload)
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA1, sum[:], sig)

	case sigAlgECDSASHA256:
		sum := sha256.Sum256(payload)
		return verifyXMLDSigECDSA(pub, sum[:], sig)

	case sigAlgECDSASHA384:
		sum := sha512.Sum384(payload)
		return verifyXMLDSigECDSA(pub, sum[:], sig)

	case sigAlgECDSASHA512:
		sum := sha512.Sum512(payload)
		return verifyXMLDSigECDSA(pub, sum[:], sig)

	default:
		return fmt.Errorf("unsupported SignatureMethod %q", sigAlg)
	}
}

func verifyXMLDSigECDSA(pub crypto.PublicKey, digest, sig []byte) error {
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("key is not ECDSA")
	}
	keyBytes := (ecPub.Curve.Params().BitSize + 7) / 8
	if len(sig) == 2*keyBytes {
		r := new(big.Int).SetBytes(sig[:keyBytes])
		s := new(big.Int).SetBytes(sig[keyBytes:])
		if ecdsa.Verify(ecPub, digest, r, s) {
			return nil
		}
	}
	if ecdsa.VerifyASN1(ecPub, digest, sig) {
		return nil
	}
	return errors.New("invalid ECDSA signature")
}

// --- Strict Raw-Prefix XML DOM Parser & Exclusive/Inclusive C14N ---

type xmlAttr struct {
	Prefix       string
	Local        string
	NamespaceURI string
	Value        string
}

type xmlNode struct {
	IsText       bool
	IsComment    bool
	Text         string
	Prefix       string
	Local        string
	NamespaceURI string
	DeclaredNS   map[string]string
	InScopeNS    map[string]string
	Attrs        []xmlAttr
	Children     []*xmlNode
	Parent       *xmlNode
}

func (n *xmlNode) attrValue(local string) string {
	for _, a := range n.Attrs {
		if a.NamespaceURI == "" && a.Local == local {
			return a.Value
		}
	}
	return ""
}

func (n *xmlNode) findDirectChild(nsURI, local string) *xmlNode {
	for _, c := range n.Children {
		if !c.IsText && !c.IsComment && c.NamespaceURI == nsURI && c.Local == local {
			return c
		}
	}
	return nil
}

func (n *xmlNode) findDirectChildren(nsURI, local string) []*xmlNode {
	var out []*xmlNode
	for _, c := range n.Children {
		if !c.IsText && !c.IsComment && c.NamespaceURI == nsURI && c.Local == local {
			out = append(out, c)
		}
	}
	return out
}

func (n *xmlNode) textContent() string {
	var b strings.Builder
	for _, c := range n.Children {
		if c.IsText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

func (n *xmlNode) directChildText(nsURI, local string) string {
	child := n.findDirectChild(nsURI, local)
	if child == nil {
		return ""
	}
	return child.textContent()
}

func rejectXMLDangerousConstructs(raw []byte) error {
	upper := strings.ToUpper(string(raw))
	for _, forbidden := range []string{"<!DOCTYPE", "<!ENTITY", "<!ELEMENT", "<!ATTLIST"} {
		if strings.Contains(upper, forbidden) {
			return fmt.Errorf("saml: forbidden XML construct %s detected", forbidden)
		}
	}
	return nil
}

func parseStrictXMLDOM(raw []byte) (*xmlNode, map[string][]*xmlNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = true

	var (
		root      *xmlNode
		stack     []*xmlNode
		nodeCount int
		idIndex   = make(map[string][]*xmlNode)
	)

	for {
		tok, err := dec.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}

		switch t := tok.(type) {
		case xml.Directive:
			return nil, nil, errors.New("XML directives (DOCTYPE/ENTITY) are forbidden")

		case xml.ProcInst:
			if !strings.EqualFold(t.Target, "xml") {
				return nil, nil, fmt.Errorf("unexpected XML processing instruction %q", t.Target)
			}

		case xml.StartElement:
			nodeCount++
			if nodeCount > maxSAMLXMLNodes {
				return nil, nil, errors.New("XML document exceeds maximum node count")
			}
			if len(stack) >= maxSAMLXMLDepth {
				return nil, nil, errors.New("XML document exceeds maximum nesting depth")
			}

			var parent *xmlNode
			inScope := make(map[string]string)
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
				for k, v := range parent.InScopeNS {
					inScope[k] = v
				}
			}

			declared := make(map[string]string)
			var rawAttrs []xml.Attr
			for _, a := range t.Attr {
				switch {
				case a.Name.Space == "" && a.Name.Local == "xmlns":
					declared[""] = a.Value
					inScope[""] = a.Value
				case a.Name.Space == "xmlns":
					declared[a.Name.Local] = a.Value
					inScope[a.Name.Local] = a.Value
				default:
					rawAttrs = append(rawAttrs, a)
				}
			}

			elemNS, err := resolveXMLPrefix(t.Name.Space, inScope, true)
			if err != nil {
				return nil, nil, fmt.Errorf("element %s:%s: %w", t.Name.Space, t.Name.Local, err)
			}

			seenAttrKeys := make(map[string]struct{}, len(rawAttrs))
			attrs := make([]xmlAttr, 0, len(rawAttrs))
			for _, a := range rawAttrs {
				attrNS, err := resolveXMLPrefix(a.Name.Space, inScope, false)
				if err != nil {
					return nil, nil, fmt.Errorf("attribute %s:%s: %w", a.Name.Space, a.Name.Local, err)
				}
				dedupKey := attrNS + "\x00" + a.Name.Local
				if _, dup := seenAttrKeys[dedupKey]; dup {
					return nil, nil, fmt.Errorf("duplicate attribute %q", a.Name.Local)
				}
				seenAttrKeys[dedupKey] = struct{}{}
				attrs = append(attrs, xmlAttr{
					Prefix:       a.Name.Space,
					Local:        a.Name.Local,
					NamespaceURI: attrNS,
					Value:        a.Value,
				})
			}

			node := &xmlNode{
				Prefix:       t.Name.Space,
				Local:        t.Name.Local,
				NamespaceURI: elemNS,
				DeclaredNS:   declared,
				InScopeNS:    inScope,
				Attrs:        attrs,
				Parent:       parent,
			}

			// Index every ID/Id/id attribute across the entire document for strict uniqueness checks.
			for _, a := range attrs {
				if a.NamespaceURI == "" && (a.Local == "ID" || a.Local == "Id" || a.Local == "id") {
					val := strings.TrimSpace(a.Value)
					if val != "" {
						idIndex[val] = append(idIndex[val], node)
					}
				}
			}

			if parent == nil {
				if root != nil {
					return nil, nil, errors.New("multiple root XML elements")
				}
				root = node
			} else {
				parent.Children = append(parent.Children, node)
			}
			stack = append(stack, node)

		case xml.EndElement:
			if len(stack) == 0 {
				return nil, nil, fmt.Errorf("unexpected closing tag %s:%s", t.Name.Space, t.Name.Local)
			}
			top := stack[len(stack)-1]
			if top.Prefix != t.Name.Space || top.Local != t.Name.Local {
				return nil, nil, fmt.Errorf("mismatched closing tag %s:%s (expected %s:%s)", t.Name.Space, t.Name.Local, top.Prefix, top.Local)
			}
			stack = stack[:len(stack)-1]

		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(t)) != "" {
					return nil, nil, errors.New("unexpected non-whitespace text outside root element")
				}
				continue
			}
			parent := stack[len(stack)-1]
			parent.Children = append(parent.Children, &xmlNode{
				IsText: true,
				Text:   string(t),
				Parent: parent,
			})

		case xml.Comment:
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, &xmlNode{
					IsComment: true,
					Text:      string(t),
					Parent:    parent,
				})
			}
		}
	}

	if len(stack) != 0 {
		return nil, nil, errors.New("unclosed XML element")
	}
	if root == nil {
		return nil, nil, errors.New("empty XML document")
	}
	return root, idIndex, nil
}

func resolveXMLPrefix(prefix string, inScope map[string]string, isElement bool) (string, error) {
	if prefix == "" {
		if isElement {
			return inScope[""], nil
		}
		return "", nil
	}
	if prefix == "xml" {
		return xmlNamespaceURI, nil
	}
	uri, ok := inScope[prefix]
	if !ok {
		return "", fmt.Errorf("undeclared namespace prefix %q", prefix)
	}
	return uri, nil
}

type c14nMode int

const (
	c14nModeExclusive c14nMode = iota
	c14nModeInclusive
)

func parseC14NAlgorithm(alg string) (c14nMode, bool, bool) {
	switch alg {
	case c14nExc:
		return c14nModeExclusive, false, true
	case c14nExcComments:
		return c14nModeExclusive, true, true
	case c14nInc, c14nIncAlt:
		return c14nModeInclusive, false, true
	case c14nIncComments, c14nIncAltComments:
		return c14nModeInclusive, true, true
	default:
		return c14nModeExclusive, false, false
	}
}

func extractInclusivePrefixes(parent *xmlNode) []string {
	if parent == nil {
		return nil
	}
	inc := parent.findDirectChild(xmlExcC14NNS, "InclusiveNamespaces")
	if inc == nil {
		return nil
	}
	raw := strings.TrimSpace(inc.attrValue("PrefixList"))
	if raw == "" {
		return nil
	}
	return strings.Fields(raw)
}

func canonicalizeNode(
	root *xmlNode,
	exclude *xmlNode,
	mode c14nMode,
	withComments bool,
	inclusivePrefixes []string,
) []byte {
	var buf bytes.Buffer
	rendered := make(map[string]string)
	writeCanonicalElement(&buf, root, exclude, mode, withComments, inclusivePrefixes, rendered)
	return buf.Bytes()
}

func writeCanonicalElement(
	buf *bytes.Buffer,
	n *xmlNode,
	exclude *xmlNode,
	mode c14nMode,
	withComments bool,
	inclusivePrefixes []string,
	renderedNS map[string]string,
) {
	if n == nil || n == exclude {
		return
	}
	if n.IsText {
		writeC14NText(buf, n.Text)
		return
	}
	if n.IsComment {
		if withComments {
			buf.WriteString("<!--")
			buf.WriteString(n.Text)
			buf.WriteString("-->")
		}
		return
	}

	nextRendered := make(map[string]string, len(renderedNS)+4)
	for k, v := range renderedNS {
		nextRendered[k] = v
	}

	candidatePrefixes := make(map[string]struct{})
	if mode == c14nModeInclusive {
		for p := range n.InScopeNS {
			if p != "xml" {
				candidatePrefixes[p] = struct{}{}
			}
		}
		if renderedNS[""] != "" {
			candidatePrefixes[""] = struct{}{}
		}
	} else {
		// Exclusive C14N: visibly utilized prefixes on this element plus InclusiveNamespaces PrefixList.
		if n.Prefix != "xml" {
			candidatePrefixes[n.Prefix] = struct{}{}
		}
		for _, a := range n.Attrs {
			if a.Prefix != "" && a.Prefix != "xml" {
				candidatePrefixes[a.Prefix] = struct{}{}
			}
		}
		for _, inc := range inclusivePrefixes {
			if inc == "#default" {
				candidatePrefixes[""] = struct{}{}
			} else if inc != "" && inc != "xml" {
				candidatePrefixes[inc] = struct{}{}
			}
		}
	}

	type nsDecl struct {
		prefix string
		uri    string
	}
	var nsDecls []nsDecl
	for p := range candidatePrefixes {
		uri := n.InScopeNS[p]
		if p == "" {
			if uri != "" {
				if nextRendered[""] != uri {
					nsDecls = append(nsDecls, nsDecl{prefix: "", uri: uri})
					nextRendered[""] = uri
				}
			} else if nextRendered[""] != "" {
				nsDecls = append(nsDecls, nsDecl{prefix: "", uri: ""})
				delete(nextRendered, "")
			}
			continue
		}
		if uri != "" && nextRendered[p] != uri {
			nsDecls = append(nsDecls, nsDecl{prefix: p, uri: uri})
			nextRendered[p] = uri
		}
	}

	sort.Slice(nsDecls, func(i, j int) bool {
		return nsDecls[i].prefix < nsDecls[j].prefix
	})

	attrs := make([]xmlAttr, len(n.Attrs))
	copy(attrs, n.Attrs)
	sort.Slice(attrs, func(i, j int) bool {
		if attrs[i].NamespaceURI != attrs[j].NamespaceURI {
			return attrs[i].NamespaceURI < attrs[j].NamespaceURI
		}
		return attrs[i].Local < attrs[j].Local
	})

	buf.WriteByte('<')
	writeQualifiedName(buf, n.Prefix, n.Local)
	for _, ns := range nsDecls {
		if ns.prefix == "" {
			buf.WriteString(` xmlns="`)
		} else {
			buf.WriteString(" xmlns:")
			buf.WriteString(ns.prefix)
			buf.WriteString(`="`)
		}
		writeC14NAttrValue(buf, ns.uri)
		buf.WriteByte('"')
	}
	for _, a := range attrs {
		buf.WriteByte(' ')
		writeQualifiedName(buf, a.Prefix, a.Local)
		buf.WriteString(`="`)
		writeC14NAttrValue(buf, a.Value)
		buf.WriteByte('"')
	}
	buf.WriteByte('>')

	for _, c := range n.Children {
		writeCanonicalElement(buf, c, exclude, mode, withComments, inclusivePrefixes, nextRendered)
	}

	buf.WriteString("</")
	writeQualifiedName(buf, n.Prefix, n.Local)
	buf.WriteByte('>')
}

func writeQualifiedName(buf *bytes.Buffer, prefix, local string) {
	if prefix != "" {
		buf.WriteString(prefix)
		buf.WriteByte(':')
	}
	buf.WriteString(local)
}

func writeC14NAttrValue(buf *bytes.Buffer, val string) {
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '&':
			buf.WriteString("&amp;")
		case '<':
			buf.WriteString("&lt;")
		case '"':
			buf.WriteString("&quot;")
		case '\t':
			buf.WriteString("&#x9;")
		case '\n':
			buf.WriteString("&#xA;")
		case '\r':
			buf.WriteString("&#xD;")
		default:
			buf.WriteByte(val[i])
		}
	}
}

func writeC14NText(buf *bytes.Buffer, val string) {
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '&':
			buf.WriteString("&amp;")
		case '<':
			buf.WriteString("&lt;")
		case '>':
			buf.WriteString("&gt;")
		case '\r':
			buf.WriteString("&#xD;")
		default:
			buf.WriteByte(val[i])
		}
	}
}

func parseSAMLCertificatesPEM(pemData string) ([]*x509.Certificate, error) {
	rest := []byte(strings.TrimSpace(pemData))
	if len(rest) == 0 {
		return nil, errors.New("certificate PEM is empty")
	}

	var certs []*x509.Certificate
	for len(rest) > 0 {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = bytes.TrimSpace(remaining)
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse x509 certificate: %w", err)
		}
		switch cert.PublicKey.(type) {
		case *rsa.PublicKey, *ecdsa.PublicKey:
			certs = append(certs, cert)
		default:
			return nil, fmt.Errorf("unsupported certificate public key type %T", cert.PublicKey)
		}
	}
	if len(certs) == 0 {
		return nil, errors.New("no valid X.509 CERTIFICATE PEM blocks found")
	}
	return certs, nil
}

func parseSAMLTime(raw string) (time.Time, error) {
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05.999999999Z",
	}
	for _, layout := range formats {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse SAML timestamp %q", raw)
}

func stripWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

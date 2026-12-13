package auth

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	// #nosec G505 -- SHA1 used in test to verify legacy SAML rsa-sha1 compatibility
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testSAMLIdP struct {
	rsaKey   *rsa.PrivateKey
	rsaCert  string
	ecKey    *ecdsa.PrivateKey
	ecCert   string
	entityID string
	ssoURL   string
}

func newTestSAMLIdP(t *testing.T) *testSAMLIdP {
	t.Helper()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsaPEM := makeSelfSignedCertPEM(t, rsaKey, &rsaKey.PublicKey)

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecPEM := makeSelfSignedCertPEM(t, ecKey, &ecKey.PublicKey)

	return &testSAMLIdP{
		rsaKey:   rsaKey,
		rsaCert:  rsaPEM,
		ecKey:    ecKey,
		ecCert:   ecPEM,
		entityID: "https://idp.example.com/metadata",
		ssoURL:   "https://idp.example.com/sso",
	}
}

func makeSelfSignedCertPEM(t *testing.T, priv crypto.Signer, pub crypto.PublicKey) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-saml-idp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type samlTestBuildOpts struct {
	responseID   string
	assertionID  string
	inResponseTo string
	destination  string
	issuer       string
	audience     string
	statusCode   string
	nameID       string
	email        string
	displayName  string
	groups       []string
	orgID        string
	notBefore    time.Time
	notOnOrAfter time.Time
	signTarget   string // "assertion", "response", or "none"
	sigAlg       string // sigAlgRSASHA256, sigAlgRSASHA1, sigAlgECDSASHA256
}

func defaultSAMLOpts(now time.Time) samlTestBuildOpts {
	return samlTestBuildOpts{
		responseID:   "_resp-001",
		assertionID:  "_assert-001",
		destination:  "https://sp.example.com/saml/acs",
		issuer:       "https://idp.example.com/metadata",
		audience:     "https://sp.example.com/saml/metadata",
		statusCode:   samlStatusSuccess,
		nameID:       "alice@example.com",
		email:        "alice@example.com",
		displayName:  "Alice Example",
		groups:       []string{"engineering"},
		orgID:        "org-1",
		notBefore:    now.Add(-1 * time.Minute),
		notOnOrAfter: now.Add(5 * time.Minute),
		signTarget:   "assertion",
		sigAlg:       sigAlgRSASHA256,
	}
}

func buildSignedSAMLResponseXML(t *testing.T, idp *testSAMLIdP, opts samlTestBuildOpts) string {
	t.Helper()

	irtRespAttr := ""
	irtSubjAttr := ""
	if opts.inResponseTo != "" {
		irtRespAttr = fmt.Sprintf(` InResponseTo="%s"`, opts.inResponseTo)
		irtSubjAttr = fmt.Sprintf(` InResponseTo="%s"`, opts.inResponseTo)
	}

	var attrBuilder strings.Builder
	writeAttr := func(name, friendly string, vals ...string) {
		if len(vals) == 0 {
			return
		}
		fmt.Fprintf(&attrBuilder, `<saml:Attribute Name="%s"`, name)
		if friendly != "" {
			fmt.Fprintf(&attrBuilder, ` FriendlyName="%s"`, friendly)
		}
		attrBuilder.WriteString(">")
		for _, v := range vals {
			fmt.Fprintf(&attrBuilder, `<saml:AttributeValue>%s</saml:AttributeValue>`, v)
		}
		attrBuilder.WriteString(`</saml:Attribute>`)
	}
	if opts.email != "" {
		writeAttr("urn:oid:0.9.2342.19200300.100.1.3", "mail", opts.email)
	}
	if opts.displayName != "" {
		writeAttr("urn:oid:2.16.840.1.113730.3.1.241", "displayName", opts.displayName)
	}
	if len(opts.groups) > 0 {
		writeAttr("http://schemas.microsoft.com/ws/2008/06/identity/claims/groups", "groups", opts.groups...)
	}
	if opts.orgID != "" {
		writeAttr("org_id", "org_id", opts.orgID)
	}

	issueInstant := opts.notBefore.UTC().Format(time.RFC3339)
	notBeforeStr := opts.notBefore.UTC().Format(time.RFC3339)
	notOnOrAfterStr := opts.notOnOrAfter.UTC().Format(time.RFC3339)

	assertionPlaceholder := "<!--ASSERT_SIG-->"
	respPlaceholder := "<!--RESP_SIG-->"

	unsignedXML := fmt.Sprintf(
		`<samlp:Response xmlns:samlp="%s" xmlns:saml="%s" ID="%s" Version="2.0" IssueInstant="%s" Destination="%s"%s>`+
			`<saml:Issuer>%s</saml:Issuer>`+
			`%s`+
			`<samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>`+
			`<saml:Assertion ID="%s" Version="2.0" IssueInstant="%s">`+
			`<saml:Issuer>%s</saml:Issuer>`+
			`%s`+
			`<saml:Subject>`+
			`<saml:NameID Format="%s">%s</saml:NameID>`+
			`<saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer">`+
			`<saml:SubjectConfirmationData Recipient="%s" NotOnOrAfter="%s"%s/>`+
			`</saml:SubjectConfirmation>`+
			`</saml:Subject>`+
			`<saml:Conditions NotBefore="%s" NotOnOrAfter="%s">`+
			`<saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction>`+
			`</saml:Conditions>`+
			`<saml:AuthnStatement AuthnInstant="%s" SessionIndex="sess-42">`+
			`<saml:AuthnContext><saml:AuthnContextClassRef>urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport</saml:AuthnContextClassRef></saml:AuthnContext>`+
			`</saml:AuthnStatement>`+
			`<saml:AttributeStatement>%s</saml:AttributeStatement>`+
			`</saml:Assertion>`+
			`</samlp:Response>`,
		samlNSProtocol, samlNSAssertion, opts.responseID, issueInstant, opts.destination, irtRespAttr,
		opts.issuer,
		respPlaceholder,
		opts.statusCode,
		opts.assertionID, issueInstant,
		opts.issuer,
		assertionPlaceholder,
		samlNameIDEmail, opts.nameID,
		opts.destination, notOnOrAfterStr, irtSubjAttr,
		notBeforeStr, notOnOrAfterStr,
		opts.audience,
		issueInstant,
		attrBuilder.String(),
	)

	if opts.signTarget == "none" {
		out := strings.ReplaceAll(unsignedXML, respPlaceholder, "")
		return strings.ReplaceAll(out, assertionPlaceholder, "")
	}

	// Remove placeholders before computing canonical digest of the unsigned target element.
	cleanForDigest := strings.ReplaceAll(unsignedXML, respPlaceholder, "")
	cleanForDigest = strings.ReplaceAll(cleanForDigest, assertionPlaceholder, "")

	root, _, err := parseStrictXMLDOM([]byte(cleanForDigest))
	require.NoError(t, err)

	var targetNode *xmlNode
	var targetID string
	if opts.signTarget == "response" {
		targetNode = root
		targetID = opts.responseID
	} else {
		targetNode = root.findDirectChild(samlNSAssertion, "Assertion")
		require.NotNil(t, targetNode)
		targetID = opts.assertionID
	}

	digestAlg := digestAlgSHA256
	if opts.sigAlg == sigAlgRSASHA1 {
		digestAlg = digestAlgSHA1
	}

	canonTarget := canonicalizeNode(targetNode, nil, c14nModeExclusive, false, nil)
	digestBytes, err := computeXMLDigest(digestAlg, canonTarget)
	require.NoError(t, err)
	digestB64 := base64.StdEncoding.EncodeToString(digestBytes)

	signedInfoXML := fmt.Sprintf(
		`<ds:SignedInfo xmlns:ds="%s">`+
			`<ds:CanonicalizationMethod Algorithm="%s"></ds:CanonicalizationMethod>`+
			`<ds:SignatureMethod Algorithm="%s"></ds:SignatureMethod>`+
			`<ds:Reference URI="#%s">`+
			`<ds:Transforms>`+
			`<ds:Transform Algorithm="%s"></ds:Transform>`+
			`<ds:Transform Algorithm="%s"></ds:Transform>`+
			`</ds:Transforms>`+
			`<ds:DigestMethod Algorithm="%s"></ds:DigestMethod>`+
			`<ds:DigestValue>%s</ds:DigestValue>`+
			`</ds:Reference>`+
			`</ds:SignedInfo>`,
		xmlDSigNS, c14nExc, opts.sigAlg, targetID,
		samlTransformEnvelop, c14nExc, digestAlg, digestB64,
	)

	siNode, _, err := parseStrictXMLDOM([]byte(signedInfoXML))
	require.NoError(t, err)
	canonSI := canonicalizeNode(siNode, nil, c14nModeExclusive, false, nil)

	sigBytes := signPayloadForTest(t, idp, opts.sigAlg, canonSI)
	sigB64 := base64.StdEncoding.EncodeToString(sigBytes)

	// Build ds:Signature without repeating xmlns:ds on SignedInfo so exc-c14n pulls it from parent ds:Signature.
	innerSignedInfo := strings.Replace(signedInfoXML, fmt.Sprintf(` xmlns:ds="%s"`, xmlDSigNS), "", 1)
	sigBlock := fmt.Sprintf(
		`<ds:Signature xmlns:ds="%s">%s<ds:SignatureValue>%s</ds:SignatureValue></ds:Signature>`,
		xmlDSigNS, innerSignedInfo, sigB64,
	)

	if opts.signTarget == "response" {
		out := strings.Replace(unsignedXML, respPlaceholder, sigBlock, 1)
		return strings.Replace(out, assertionPlaceholder, "", 1)
	}
	out := strings.Replace(unsignedXML, assertionPlaceholder, sigBlock, 1)
	return strings.Replace(out, respPlaceholder, "", 1)
}

func signPayloadForTest(t *testing.T, idp *testSAMLIdP, sigAlg string, payload []byte) []byte {
	t.Helper()
	switch sigAlg {
	case sigAlgRSASHA256:
		sum := sha256.Sum256(payload)
		sig, err := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, sum[:])
		require.NoError(t, err)
		return sig
	case sigAlgRSASHA1:
		// #nosec G401 -- SHA1 used in test to verify legacy SAML rsa-sha1 verification
		sum := sha1.Sum(payload)
		sig, err := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA1, sum[:])
		require.NoError(t, err)
		return sig
	case sigAlgECDSASHA256:
		sum := sha256.Sum256(payload)
		r, s, err := ecdsa.Sign(rand.Reader, idp.ecKey, sum[:])
		require.NoError(t, err)
		out := make([]byte, 64)
		r.FillBytes(out[:32])
		s.FillBytes(out[32:])
		return out
	default:
		t.Fatalf("unsupported test sigAlg %s", sigAlg)
		return nil
	}
}

func newTestSAMLSP(t *testing.T, idp *testSAMLIdP, now time.Time, mutate func(*SAMLConfig)) *SAMLServiceProvider {
	t.Helper()
	cfg := SAMLConfig{
		Enabled:      true,
		ProviderName: "Corp SAML",
		EntityID:     "https://sp.example.com/saml/metadata",
		ACSURL:       "https://sp.example.com/saml/acs",
		IdPSSOURL:    idp.ssoURL,
		IdPEntityID:  idp.entityID,
		IdPCertPEM:   idp.rsaCert,
		GroupRoleMapping: map[string]string{
			"platform-admins": "platform_admin",
			"org-admins":      "org_admin",
			"engineering":     "team_admin",
		},
		AdminEmails: []string{"superadmin@example.com"},
		ClockSkew:   30 * time.Second,
		SessionTTL:  4 * time.Hour,
		Now:         func() time.Time { return now },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	sp, err := NewSAMLServiceProvider(cfg)
	require.NoError(t, err)
	return sp
}

func TestSAMLMetadataAndAuthnRequest(t *testing.T) {
	idp := newTestSAMLIdP(t)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	sp := newTestSAMLSP(t, idp, now, nil)

	assert.Equal(t, "Corp SAML", sp.ProviderName())

	metaBytes, err := sp.MetadataXML()
	require.NoError(t, err)
	metaStr := string(metaBytes)
	assert.Contains(t, metaStr, "EntityDescriptor")
	assert.Contains(t, metaStr, `entityID="https://sp.example.com/saml/metadata"`)
	assert.Contains(t, metaStr, "SPSSODescriptor")
	assert.Contains(t, metaStr, "AssertionConsumerService")
	assert.Contains(t, metaStr, `Location="https://sp.example.com/saml/acs"`)

	redirectURL, reqID, err := sp.BuildAuthnRequest("/dashboard")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(reqID, "id-"))

	parsedURL, err := url.Parse(redirectURL)
	require.NoError(t, err)
	assert.Equal(t, "idp.example.com", parsedURL.Host)
	assert.Equal(t, "/dashboard", parsedURL.Query().Get("RelayState"))

	deflated, err := base64.StdEncoding.DecodeString(parsedURL.Query().Get("SAMLRequest"))
	require.NoError(t, err)
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(deflated)))
	require.NoError(t, err)

	var decoded struct {
		XMLName xml.Name
		ID      string `xml:"ID,attr"`
		ACS     string `xml:"AssertionConsumerServiceURL,attr"`
		Issuer  string `xml:"Issuer"`
	}
	require.NoError(t, xml.Unmarshal(inflated, &decoded))
	assert.Equal(t, "AuthnRequest", decoded.XMLName.Local)
	assert.Equal(t, reqID, decoded.ID)
	assert.Equal(t, "https://sp.example.com/saml/acs", decoded.ACS)
	assert.Equal(t, "https://sp.example.com/saml/metadata", decoded.Issuer)
}

func TestSAMLValidateResponse_ValidFlowsAndAlgorithms(t *testing.T) {
	idp := newTestSAMLIdP(t)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("SP-initiated signed Assertion RSA-SHA256", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		_, reqID, err := sp.BuildAuthnRequest("/app")
		require.NoError(t, err)

		opts := defaultSAMLOpts(now)
		opts.inResponseTo = reqID
		opts.signTarget = "assertion"
		opts.sigAlg = sigAlgRSASHA256

		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		b64 := base64.StdEncoding.EncodeToString([]byte(rawXML))

		identity, err := sp.ValidateResponse(b64, "/app")
		require.NoError(t, err)
		assert.Equal(t, "alice@example.com", identity.NameID)
		assert.Equal(t, "alice@example.com", identity.Email)
		assert.Equal(t, "Alice Example", identity.Name)
		assert.Equal(t, []string{"engineering"}, identity.Groups)
		assert.Equal(t, "org-1", identity.OrgID)
		assert.Equal(t, "team_admin", identity.Role)
		assert.Equal(t, "sess-42", identity.SessionIndex)
		assert.Equal(t, "/app", identity.RelayState)
	})

	t.Run("Signed Response RSA-SHA256 and AdminEmail promotion", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.assertionID = "_assert-resp-signed"
		opts.signTarget = "response"
		opts.email = "superadmin@example.com"
		opts.nameID = "superadmin@example.com"
		opts.groups = nil

		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		identity, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(rawXML)), "")
		require.NoError(t, err)
		assert.Equal(t, "platform_admin", identity.Role)
	})

	t.Run("Signed Assertion RSA-SHA1 legacy compatibility", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.assertionID = "_assert-sha1"
		opts.sigAlg = sigAlgRSASHA1
		opts.groups = []string{"org-admins"}

		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		identity, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(rawXML)), "")
		require.NoError(t, err)
		assert.Equal(t, "org_admin", identity.Role)
	})

	t.Run("Signed Assertion ECDSA-SHA256", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, func(c *SAMLConfig) {
			c.IdPCertPEM = idp.ecCert
		})
		opts := defaultSAMLOpts(now)
		opts.assertionID = "_assert-ecdsa"
		opts.sigAlg = sigAlgECDSASHA256
		opts.groups = []string{"unmapped-group"}

		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		identity, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(rawXML)), "")
		require.NoError(t, err)
		assert.Equal(t, "viewer", identity.Role)
	})
}

func TestSAMLValidateResponse_SecurityAttacksAndRejections(t *testing.T) {
	idp := newTestSAMLIdP(t)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("tampered digest after signing is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		tampered := strings.Replace(rawXML, "alice@example.com", "admin@example.com", 1)

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(tampered)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("tampered signature value is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		start := strings.Index(rawXML, "<ds:SignatureValue>") + len("<ds:SignatureValue>")
		end := strings.Index(rawXML, "</ds:SignatureValue>")
		require.Greater(t, end, start)
		sigBytes, err := base64.StdEncoding.DecodeString(rawXML[start:end])
		require.NoError(t, err)
		sigBytes[0] ^= 0xff
		corrupted := rawXML[:start] + base64.StdEncoding.EncodeToString(sigBytes) + rawXML[end:]

		_, err = sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(corrupted)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature verification failed")
	})

	t.Run("XSW wrapped unsigned sibling assertion is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		evilAssertion := fmt.Sprintf(
			`<saml:Assertion ID="_evil-assert" Version="2.0" IssueInstant="%s">`+
				`<saml:Issuer>%s</saml:Issuer>`+
				`<saml:Subject><saml:NameID>superadmin@example.com</saml:NameID></saml:Subject>`+
				`<saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions>`+
				`</saml:Assertion>`,
			now.Format(time.RFC3339), idp.entityID,
			now.Add(-time.Minute).Format(time.RFC3339), now.Add(5*time.Minute).Format(time.RFC3339),
			"https://sp.example.com/saml/metadata",
		)
		// Inject evil unsigned assertion directly under Response alongside legitimate signed assertion.
		xswXML := strings.Replace(rawXML, "</samlp:Response>", evilAssertion+"</samlp:Response>", 1)

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(xswXML)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "XSW")
	})

	t.Run("XSW signed assertion hidden in Extensions with unsigned top-level assertion is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		assertStart := strings.Index(rawXML, "<saml:Assertion ")
		assertEnd := strings.Index(rawXML, "</saml:Assertion>") + len("</saml:Assertion>")
		require.Greater(t, assertEnd, assertStart)
		legitSignedAssertion := rawXML[assertStart:assertEnd]

		evilUnsignedAssertion := fmt.Sprintf(
			`<saml:Assertion ID="_evil-top" Version="2.0" IssueInstant="%s">`+
				`<saml:Issuer>%s</saml:Issuer>`+
				`<saml:Subject><saml:NameID>superadmin@example.com</saml:NameID></saml:Subject>`+
				`<saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions>`+
				`</saml:Assertion>`,
			now.Format(time.RFC3339), idp.entityID,
			now.Add(-time.Minute).Format(time.RFC3339), now.Add(5*time.Minute).Format(time.RFC3339),
			"https://sp.example.com/saml/metadata",
		)

		wrapped := rawXML[:assertStart] +
			"<samlp:Extensions>" + legitSignedAssertion + "</samlp:Extensions>" +
			evilUnsignedAssertion +
			rawXML[assertEnd:]

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(wrapped)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsigned")
	})

	t.Run("XSW duplicate ID collision is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		dupElem := fmt.Sprintf(`<samlp:Extensions><saml:Assertion ID="%s"/></samlp:Extensions>`, opts.assertionID)
		withDupID := strings.Replace(rawXML, "<samlp:Status>", dupElem+"<samlp:Status>", 1)

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(withDupID)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ambiguous")
	})

	t.Run("XXE DOCTYPE and ENTITY injection is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)
		xxeXML := `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]>` + rawXML

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(xxeXML)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden XML construct")
	})

	t.Run("expired assertion beyond clock skew is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.notBefore = now.Add(-10 * time.Minute)
		opts.notOnOrAfter = now.Add(-2 * time.Minute)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(rawXML)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expired")
	})

	t.Run("future NotBefore beyond clock skew is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.notBefore = now.Add(5 * time.Minute)
		opts.notOnOrAfter = now.Add(15 * time.Minute)
		rawXML := buildSignedSAMLResponseXML(t, idp, opts)

		_, err := sp.ValidateResponse(base64.StdEncoding.EncodeToString([]byte(rawXML)), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not yet valid")
	})

	t.Run("replay attack with same Assertion ID is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.assertionID = "_assert-replay-1"
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))

		_, err := sp.ValidateResponse(b64, "")
		require.NoError(t, err)

		_, err = sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "replayed")
	})

	t.Run("wrong audience is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.audience = "https://other-sp.example.com/metadata"
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))

		_, err := sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "AudienceRestriction")
	})

	t.Run("wrong destination is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.destination = "https://evil.example.com/acs"
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))

		_, err := sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "destination")
	})

	t.Run("domain and org allowlist rejections", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, func(c *SAMLConfig) {
			c.AllowedDomains = []string{"corp.io"}
			c.AllowedOrgs = []string{"org-allowed"}
		})

		opts := defaultSAMLOpts(now)
		opts.email = "alice@outsider.org"
		opts.orgID = "org-allowed"
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))
		_, err := sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "domain")

		opts2 := defaultSAMLOpts(now)
		opts2.assertionID = "_assert-bad-org"
		opts2.email = "alice@corp.io"
		opts2.orgID = "org-other"
		b64 = base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts2)))
		_, err = sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "organization")
	})

	t.Run("non-success status code and unknown InResponseTo rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		opts := defaultSAMLOpts(now)
		opts.statusCode = "urn:oasis:names:tc:SAML:2.0:status:Requester"
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))
		_, err := sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected Success")

		opts2 := defaultSAMLOpts(now)
		opts2.inResponseTo = "id-never-issued"
		b64 = base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts2)))
		_, err = sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "InResponseTo")
	})

	t.Run("missing InResponseTo when AuthnRequest is pending is rejected", func(t *testing.T) {
		sp := newTestSAMLSP(t, idp, now, nil)
		_, _, err := sp.BuildAuthnRequest("")
		require.NoError(t, err)

		opts := defaultSAMLOpts(now)
		opts.inResponseTo = ""
		b64 := base64.StdEncoding.EncodeToString([]byte(buildSignedSAMLResponseXML(t, idp, opts)))
		_, err = sp.ValidateResponse(b64, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing InResponseTo")
	})
}

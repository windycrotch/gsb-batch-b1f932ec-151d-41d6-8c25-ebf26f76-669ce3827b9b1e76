package api

// Real-HTTP helpers for the consistency and load tests: every request here
// goes over TCP through the same mux the binary serves, against a real
// SQLite file. Nothing in these files stubs storage or the transport.

import (
	"bytes"
	"compress/flate"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// apiServe mounts the server's routes on a real loopback TCP listener and
// returns a client that never follows redirects (the 302 carrying the code
// is the artifact under test).
func apiServe(t *testing.T, server *Server) (*httptest.Server, *http.Client) {
	t.Helper()
	ts := httptest.NewServer(server.Routes())
	t.Cleanup(ts.Close)
	client := ts.Client()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return ts, client
}

// apiStartLogin drives the real GET /authorize and mints the IdP's answer
// for the login it started: the request ID is decoded from the deflated
// AuthnRequest on the redirect, the relay state read from the same URL.
func apiStartLogin(t *testing.T, client *http.Client, base string, idpKey *rsa.PrivateKey, idpCert *x509.Certificate) (samlResponse, relay string) {
	t.Helper()
	resp, err := client.Get(base + "/authorize?tenant=acme&redirect_uri=" +
		url.QueryEscape(apiApp) + "&connection=conn-saml")
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	location, err := resp.Location()
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("authorize: no redirect: %v", err)
	}
	requestID, relay := decodeAuthnRequest(t, location.String())
	response, mintedRelay := apiMint(t, idpKey, idpCert, requestID, relay)
	return response, mintedRelay
}

// decodeAuthnRequest pulls the request ID and relay state out of the IdP
// redirect Keyway produced: SAMLRequest is base64(raw-DEFLATE(AuthnRequest
// XML)), RelayState travels as its own query parameter.
func decodeAuthnRequest(t *testing.T, location string) (requestID, relay string) {
	t.Helper()
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse IdP redirect: %v", err)
	}
	query := parsed.Query()
	compressed, err := base64.StdEncoding.DecodeString(query.Get("SAMLRequest"))
	if err != nil {
		t.Fatalf("decode SAMLRequest: %v", err)
	}
	xmlBytes, err := io.ReadAll(flate.NewReader(bytes.NewReader(compressed)))
	if err != nil {
		t.Fatalf("inflate SAMLRequest: %v", err)
	}
	var authnRequest struct {
		ID string `xml:"ID,attr"`
	}
	if err := xml.Unmarshal(xmlBytes, &authnRequest); err != nil {
		t.Fatalf("parse AuthnRequest: %v", err)
	}
	if authnRequest.ID == "" || query.Get("RelayState") == "" {
		t.Fatalf("AuthnRequest missing ID or RelayState: %q", location)
	}
	return authnRequest.ID, query.Get("RelayState")
}

// apiCallback posts one SAML callback and returns the response for the
// caller to inspect and close.
func apiCallback(client *http.Client, base, samlResponse, relay string) *http.Response {
	form := url.Values{"SAMLResponse": {samlResponse}, "RelayState": {relay}}
	resp, err := client.Post(base+"/callback/saml/conn-saml",
		"application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return &http.Response{StatusCode: -1, Body: http.NoBody}
	}
	return resp
}

// apiToken posts one code redemption and returns the response for the
// caller to inspect and close.
func apiToken(client *http.Client, base, code string) *http.Response {
	form := url.Values{"code": {code}, "redirect_uri": {apiApp}}
	resp, err := client.Post(base+"/token",
		"application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return &http.Response{StatusCode: -1, Body: http.NoBody}
	}
	return resp
}

// drain consumes and closes one response body so the connection is reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// codeFromRedirect extracts the single-use code from a callback's 302.
func codeFromRedirect(t *testing.T, resp *http.Response) string {
	t.Helper()
	location, err := resp.Location()
	if err != nil {
		t.Fatalf("callback: no redirect: %v", err)
	}
	code := location.Query().Get("code")
	if code == "" {
		t.Fatalf("callback redirect carries no code: %q", location.String())
	}
	return code
}

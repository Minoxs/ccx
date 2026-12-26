package main

import (
	"errors"
	"log"
	"net/http"
	"net/url"
)

var errUnauthorized = errors.New("401 Unauthorized")

// roundTrip sends r on the named account and replays it once on a renewed token
// when the upstream answers 401, since a token can be revoked before it expires
func (m *manager) roundTrip(name, token string, r *http.Request, body []byte, upstream *url.URL, beta string) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(buildUpstream(r, body, upstream, token, beta))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return m.meterTokens(name, r.URL.Path, resp), nil
	}
	renewed, err := m.renewToken(name, token)
	if err != nil {
		log.Printf("account %s: token rejected: %v; run: ccx login %s", name, err, name)
		return resp, nil
	}
	resp.Body.Close()
	resp, err = http.DefaultTransport.RoundTrip(buildUpstream(r, body, upstream, renewed, beta))
	if err != nil {
		return nil, err
	}
	return m.meterTokens(name, r.URL.Path, resp), nil
}

// renewToken replaces an access token the upstream rejected. Requests rejected
// together share one refresh
func (m *manager) renewToken(name, rejected string) (string, error) {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	prof, creds, err := m.loadCreds(name)
	if err != nil {
		return "", err
	}
	if creds.AccessToken != rejected && !creds.expired() {
		return creds.AccessToken, nil
	}

	_, fresh, err := m.p.rotateToken(prof, creds)
	if err != nil {
		return "", err
	}
	log.Printf("account %s: renewed rejected token", name)
	return fresh.AccessToken, nil
}

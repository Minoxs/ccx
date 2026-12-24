package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
)

// orgDenied reports whether the upstream refused the account's subscription
// itself, as it does after a downgrade to the free tier. Other 403s can be
// specific to one request and say nothing about the account. The body stays
// readable for the caller
func orgDenied(resp *http.Response) bool {
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	payload, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(payload))

	var v struct {
		Error struct {
			Details struct {
				Code string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(payload, &v)
	return v.Error.Details.Code == "oauth_not_allowed_for_organization"
}

// markInactive takes the account out of rotation until ccx use or a new sign-in
// brings it back
func (m *manager) markInactive(name string) {
	// A token refresh rewrites the same profile file
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	prof, err := m.p.readProfile(name)
	if err != nil {
		log.Printf("mark %s inactive: %v", name, err)
		return
	}
	if prof.Inactive {
		return
	}
	prof.Inactive = true
	if err := m.p.saveProfile(prof); err != nil {
		log.Printf("mark %s inactive: %v", name, err)
		return
	}
	m.clearLimited(name)
	if h, ok := readPin(m.p.holdFile()); ok && h.Name == name {
		_ = os.Remove(m.p.holdFile())
	}
	log.Printf("account %s: inactive, its organization does not allow OAuth", name)
}

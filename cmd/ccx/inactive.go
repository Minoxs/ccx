package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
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

// markInactive takes the account out of rotation until ccx enable, ccx use or a
// new sign-in brings it back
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
	_ = dropPin(m.p.holdFile(), name)
	log.Printf("account %s: inactive, its organization does not allow OAuth", name)
}

func cmdDisable(p paths, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: ccx disable <name>...")
	}
	profs, err := p.readProfiles(args)
	if err != nil {
		return err
	}
	usable, err := p.usableProfiles()
	if err != nil {
		return err
	}
	// The proxy falls back to the chosen account when none is usable, which
	// would spend an account disabled here
	left := slices.DeleteFunc(usable, func(prof Profile) bool { return hasProfile(profs, prof.Name) })
	if len(left) == 0 {
		return fmt.Errorf("that leaves no account in rotation; nothing disabled")
	}

	for _, prof := range profs {
		prof.Inactive = true
		if err := p.saveProfile(prof); err != nil {
			return err
		}
		if err := dropPin(p.holdFile(), prof.Name); err != nil {
			return err
		}
		if err := p.dropBurn(prof.Name); err != nil {
			return err
		}
		fmt.Printf("disabled %q (%s)\n", prof.Name, prof.Email)
	}
	return nil
}

func cmdEnable(p paths, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: ccx enable <name>...")
	}
	profs, err := p.readProfiles(args)
	if err != nil {
		return err
	}
	for _, prof := range profs {
		prof.Inactive = false
		if err := p.saveProfile(prof); err != nil {
			return err
		}
		fmt.Printf("enabled %q (%s)\n", prof.Name, prof.Email)
	}
	return nil
}

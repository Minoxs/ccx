package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

var errNoProfile = errors.New("no profile")

type Profile struct {
	Name     string   `json:"name"`
	Email    string   `json:"email"`
	SavedAt  string   `json:"savedAt"`
	Inactive bool     `json:"inactive,omitempty"`
	Identity Identity `json:"identity"`
}

func profileName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("empty profile name")
	}
	if strings.ContainsAny(name, `/\:*?"<>|`) {
		return "", fmt.Errorf("profile name %q has illegal characters", name)
	}
	return name, nil
}

func (p paths) profilePath(name string) string {
	return filepath.Join(p.profilesDir, name+".json")
}

func (p paths) saveProfile(prof Profile) error {
	if err := os.MkdirAll(p.profilesDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(prof, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p.profilePath(prof.Name), data, 0o600)
}

// loadProfile returns the named profile carrying the newest credentials for its
// account, which are the live login's when Claude Code refreshed them last
func (p paths) loadProfile(name string) (Profile, error) {
	prof, err := p.readProfile(name)
	if err != nil {
		return Profile{}, err
	}
	return p.withLive(prof), nil
}

func (p paths) readProfile(name string) (Profile, error) {
	data, err := os.ReadFile(p.profilePath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return Profile{}, fmt.Errorf("%w named %q", errNoProfile, name)
		}
		return Profile{}, err
	}
	var prof Profile
	if err := json.Unmarshal(data, &prof); err != nil {
		return Profile{}, err
	}
	return prof, nil
}

// readProfiles fails on the first bad name, so a typo in a list of accounts
// changes none of them
func (p paths) readProfiles(raw []string) ([]Profile, error) {
	profs := make([]Profile, 0, len(raw))
	for _, arg := range raw {
		name, err := profileName(arg)
		if err != nil {
			return nil, err
		}
		prof, err := p.readProfile(name)
		if err != nil {
			return nil, err
		}
		profs = append(profs, prof)
	}
	return profs, nil
}

func (p paths) listProfiles() ([]Profile, error) {
	entries, err := os.ReadDir(p.profilesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Profile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		prof, err := p.loadProfile(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil {
			continue
		}
		out = append(out, prof)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// usableProfiles lists the profiles requests may be sent on
func (p paths) usableProfiles() ([]Profile, error) {
	profs, err := p.listProfiles()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(profs, func(prof Profile) bool { return prof.Inactive }), nil
}

func hasProfile(profs []Profile, name string) bool {
	return slices.ContainsFunc(profs, func(prof Profile) bool { return prof.Name == name })
}

func newProfile(name string, id Identity) Profile {
	return Profile{
		Name:     name,
		Email:    accountEmail(id.OAuthAccount),
		SavedAt:  time.Now().UTC().Format(time.RFC3339),
		Identity: id,
	}
}

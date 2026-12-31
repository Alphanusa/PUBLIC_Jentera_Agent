package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Program yang bisa punya profil.
const (
	ProviderCodex  = "codex"
	ProviderClaude = "claude"
)

const (
	maxProfiles    = 50
	maxProfileName = 50
	maxProfileNote = 500
)

var (
	ErrProfileName  = errors.New("isi nama profil, paling panjang 50 karakter")
	ErrProfileTaken = errors.New("nama itu sudah dipakai profil lain untuk program yang sama")
	ErrProfileNote  = errors.New("catatan paling panjang 500 karakter")
	ErrProfileMany  = errors.New("sudah ada 50 profil, hapus salah satu dulu")
	ErrProfileOwn   = errors.New("login bawaan komputer ini tidak bisa dihapus")
)

// Profile adalah satu login Codex atau Claude Code di komputer ini. Orang di komputer ini
// yang menentukan Jentera mana yang boleh memakainya. Login-nya sendiri dipegang program
// itu: package ini tidak membaca, menyimpan, atau mengirimnya.
type Profile struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Name     string   `json:"name"`
	Own      bool     `json:"own,omitempty"`       // login yang sudah ada tanpa Jentera
	Note     string   `json:"note,omitempty"`      // catatan pemakaian, dibaca user dan AI yang memimpin
	AskFirst bool     `json:"ask_first,omitempty"` // AI harus bertanya dulu setiap akan memakainya
	Links    []string `json:"links,omitempty"`     // ID Jentera yang boleh memakainya
}

// Folder adalah tempat login profil ini, atau kosong untuk login bawaan, yang ada di tempat
// programnya sendiri.
func (p Profile) Folder() string {
	if p.Own {
		return ""
	}
	return filepath.Join(home(), ".jentera", "ai", p.ID)
}

// ownProfiles melengkapi daftar dengan login bawaan, yang selalu ada.
func ownProfiles(list []Profile) []Profile {
	for _, provider := range []string{ProviderCodex, ProviderClaude} {
		if !slices.ContainsFunc(list, func(p Profile) bool { return p.Own && p.Provider == provider }) {
			list = append(list, Profile{ID: newID(), Provider: provider, Name: "Bawaan", Own: true})
		}
	}
	return list
}

// Profiles mengembalikan semua profil, dari prioritas tertinggi.
func (a *Agent) Profiles() []Profile {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := slices.Clone(a.profiles)
	for i := range list {
		list[i].Links = slices.Clone(list[i].Links)
	}
	return list
}

// editProfiles mengubah daftar profil, menyimpannya, lalu mengabari Jentera di linkID, atau
// semuanya kalau kosong. change berjalan sambil memegang a.mu.
func (a *Agent) editProfiles(linkID string, change func() error) error {
	a.mu.Lock()
	err := change()
	if err == nil {
		a.changed()
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if err := a.save(); err != nil {
		return err
	}
	a.tellChanged(linkID)
	return nil
}

// profile butuh a.mu.
func (a *Agent) profile(id string) *Profile {
	if i := slices.IndexFunc(a.profiles, func(p Profile) bool { return p.ID == id }); i >= 0 {
		return &a.profiles[i]
	}
	return nil
}

// SaveProfile menambah profil kalau ID kosong, atau mengganti nama, catatan, dan aturan
// bertanya. Profil baru belum boleh dipakai Jentera mana pun, dan ada di prioritas terakhir.
// Nama login bawaan tidak berubah.
func (a *Agent) SaveProfile(p Profile) (Profile, error) {
	p.Name, p.Note = strings.TrimSpace(p.Name), strings.TrimSpace(p.Note)
	if utf8.RuneCountInString(p.Note) > maxProfileNote {
		return Profile{}, ErrProfileNote
	}
	err := a.editProfiles("", func() error {
		saved := a.profile(p.ID)
		if p.ID != "" && saved == nil {
			return ErrNotFound
		}
		if saved != nil && saved.Own {
			saved.Note, saved.AskFirst = p.Note, p.AskFirst
			p = *saved
			return nil
		}
		if n := utf8.RuneCountInString(p.Name); n == 0 || n > maxProfileName {
			return ErrProfileName
		}
		if saved != nil {
			p.Provider = saved.Provider
		}
		if slices.ContainsFunc(a.profiles, func(other Profile) bool {
			return other.ID != p.ID && other.Provider == p.Provider && strings.EqualFold(other.Name, p.Name)
		}) {
			return ErrProfileTaken
		}
		if saved != nil {
			saved.Name, saved.Note, saved.AskFirst = p.Name, p.Note, p.AskFirst
			p = *saved
			return nil
		}
		if p.Provider != ProviderCodex && p.Provider != ProviderClaude {
			return ErrNotFound
		}
		if len(a.profiles) >= maxProfiles {
			return ErrProfileMany
		}
		p = Profile{ID: newID(), Provider: p.Provider, Name: p.Name, Note: p.Note, AskFirst: p.AskFirst}
		a.profiles = append(a.profiles, p)
		return nil
	})
	p.Links = slices.Clone(p.Links)
	return p, err
}

// AllowProfile mengizinkan satu Jentera memakai sebuah profil, atau mencabutnya. Sesi yang
// sudah berjalan tidak dihentikan.
func (a *Agent) AllowProfile(id, linkID string, on bool) error {
	return a.editProfiles(linkID, func() error {
		p := a.profile(id)
		if p == nil || a.link(linkID) == nil {
			return ErrNotFound
		}
		p.Links = slices.DeleteFunc(p.Links, func(other string) bool { return other == linkID })
		if on {
			p.Links = append(p.Links, linkID)
		}
		return nil
	})
}

// OrderProfiles mengatur prioritas, yang tertinggi lebih dulu. ids berisi semua profil.
func (a *Agent) OrderProfiles(ids []string) error {
	return a.editProfiles("", func() error {
		var list []Profile
		for _, id := range ids {
			p := a.profile(id)
			if p == nil || slices.ContainsFunc(list, func(other Profile) bool { return other.ID == id }) {
				return ErrNotFound
			}
			list = append(list, *p)
		}
		if len(list) != len(a.profiles) {
			return ErrNotFound
		}
		a.profiles = list
		return nil
	})
}

// RemoveProfile menghapus profil beserta folder login-nya. Kalau foldernya tidak bisa
// dihapus, misalnya karena masih dipakai, profilnya tetap ada tanpa izin untuk Jentera mana
// pun, supaya bisa dicoba lagi.
func (a *Agent) RemoveProfile(id string) error {
	var folder string
	err := a.editProfiles("", func() error {
		p := a.profile(id)
		if p == nil {
			return ErrNotFound
		}
		if p.Own {
			return ErrProfileOwn
		}
		folder, p.Links = p.Folder(), nil
		return nil
	})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(folder); err != nil {
		return err
	}
	return a.editProfiles("", func() error {
		a.profiles = slices.DeleteFunc(a.profiles, func(p Profile) bool { return p.ID == id })
		return nil
	})
}

// LoginChanged mengabari semua Jentera bahwa login sebuah profil berubah, supaya mereka
// memeriksanya lagi.
func (a *Agent) LoginChanged() { a.tellChanged("") }

// forgetLink mencabut semua izin sebuah Jentera. Butuh a.mu.
func (a *Agent) forgetLink(linkID string) {
	for i := range a.profiles {
		a.profiles[i].Links = slices.DeleteFunc(a.profiles[i].Links, func(id string) bool { return id == linkID })
	}
}

// profiles menjawab profil mana yang boleh dipakai Jentera yang bertanya. Yang tidak
// diizinkan tidak disebut.
func (s *session) profiles(context.Context, []byte) int {
	type item struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
		Name     string `json:"name"`
		Own      bool   `json:"own"`
		Note     string `json:"note"`
		AskFirst bool   `json:"ask_first"`
	}
	items := []item{}
	s.a.mu.Lock()
	for _, p := range s.a.profiles {
		if slices.Contains(p.Links, s.link.saved.ID) {
			items = append(items, item{p.ID, p.Provider, p.Name, p.Own, p.Note, p.AskFirst})
		}
	}
	first := !s.link.saved.Profiles
	if first {
		s.link.saved.Profiles = true
		s.a.changed()
	}
	s.a.mu.Unlock()
	if first {
		if err := s.a.save(); err != nil {
			s.a.o.Logger.Warn("Menyimpan pengaturan gagal", "error", err)
		}
	}
	return s.reply(map[string]any{"profiles": items})
}

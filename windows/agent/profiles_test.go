package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProfiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	kantor, rumah := newJentera(t, "a"), newJentera(t, "b")
	p := linked(t, kantor, rumah)
	type item struct {
		ID, Provider, Name, Note string
		Own                      bool
		AskFirst                 bool `json:"ask_first"`
	}
	told := func(j *jentera) (names []string, items []item) {
		t.Helper()
		out, _, code := j.exec("jentera-ai-profiles", nil, "")
		var answer struct{ Profiles []item }
		if err := json.Unmarshal([]byte(out), &answer); err != nil || code != 0 || answer.Profiles == nil {
			t.Fatal(out, err, code)
		}
		for _, i := range answer.Profiles {
			names = append(names, i.Name)
		}
		return names, answer.Profiles
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hears := func(j *jentera, want bool) {
		t.Helper()
		wait := 10 * time.Second
		if !want {
			wait = 200 * time.Millisecond
		}
		select {
		case <-j.changed:
			if !want {
				t.Error("Jentera yang tidak terkait diberi tahu")
			}
		case <-time.After(wait):
			if want {
				t.Fatal("Jentera tidak diberi tahu")
			}
		}
	}

	// Login bawaan ada, dan belum boleh dipakai siapa pun.
	own := p.Profiles()
	if len(own) != 2 || !own[0].Own || !own[1].Own || own[0].Provider == own[1].Provider || own[0].Folder() != "" {
		t.Fatalf("%+v", own)
	}
	if p.Links()[0].Profiles {
		t.Error("Jentera ini belum pernah bertanya")
	}
	if names, _ := told(kantor); len(names) != 0 {
		t.Error("tanpa izin:", names)
	}
	eventually(t, "Jentera ini dikenal mengikuti profil", func() bool { return p.Links()[0].Profiles && !p.Links()[1].Profiles })

	must(p.AllowProfile(own[1].ID, "a", true))
	hears(kantor, true)
	hears(rumah, false)
	added, err := p.SaveProfile(Profile{Provider: ProviderClaude, Name: " Claude kantor ", Note: "Jangan sering dipakai", AskFirst: true, Links: []string{"b"}})
	must(err)
	if added.Name != "Claude kantor" || len(added.Links) != 0 || !strings.HasSuffix(filepath.ToSlash(added.Folder()), "/.jentera/ai/"+added.ID) {
		t.Errorf("%+v", added)
	}
	must(p.AllowProfile(added.ID, "a", true))
	must(p.AllowProfile(added.ID, "a", true))
	must(p.AllowProfile(added.ID, "b", true))
	must(p.OrderProfiles([]string{added.ID, own[0].ID, own[1].ID}))
	names, items := told(kantor)
	if !slices.Equal(names, []string{"Claude kantor", "Bawaan"}) || items[0] != (item{added.ID, ProviderClaude, "Claude kantor", "Jangan sering dipakai", false, true}) || !items[1].Own {
		t.Errorf("%+v", items)
	}
	if names, _ := told(rumah); !slices.Equal(names, []string{"Claude kantor"}) {
		t.Error("Jentera kedua:", names)
	}

	// Yang salah tidak mengubah apa pun.
	for name, c := range map[string]struct{ got, want error }{
		"tanpa nama":      {second(p.SaveProfile(Profile{Provider: ProviderCodex, Name: " "})), ErrProfileName},
		"nama panjang":    {second(p.SaveProfile(Profile{Provider: ProviderCodex, Name: strings.Repeat("é", 51)})), ErrProfileName},
		"nama terpakai":   {second(p.SaveProfile(Profile{Provider: ProviderClaude, Name: "claude KANTOR"})), ErrProfileTaken},
		"catatan":         {second(p.SaveProfile(Profile{ID: added.ID, Name: "x", Note: strings.Repeat("é", 501)})), ErrProfileNote},
		"program lain":    {second(p.SaveProfile(Profile{Provider: "gemini", Name: "x"})), ErrNotFound},
		"tidak ada":       {second(p.SaveProfile(Profile{ID: "x", Name: "x"})), ErrNotFound},
		"Jentera lain":    {p.AllowProfile(added.ID, "c", true), ErrNotFound},
		"urutan kurang":   {p.OrderProfiles([]string{added.ID, own[0].ID}), ErrNotFound},
		"urutan ganda":    {p.OrderProfiles([]string{added.ID, added.ID, own[0].ID}), ErrNotFound},
		"hapus bawaan":    {p.RemoveProfile(own[0].ID), ErrProfileOwn},
		"hapus tidak ada": {p.RemoveProfile("x"), ErrNotFound},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: %v", name, c.got)
		}
	}
	changed, err := p.SaveProfile(Profile{ID: own[1].ID, Name: "Lain", Note: "Punya pribadi"})
	if err != nil || changed.Name != "Bawaan" || changed.Note != "Punya pribadi" || !slices.Equal(changed.Links, []string{"a"}) {
		t.Errorf("%+v %v", changed, err)
	}

	for len(rumah.changed) > 0 {
		<-rumah.changed
	}
	p.LoginChanged()
	hears(rumah, true)

	// Semuanya masih ada setelah aplikasi dibuka lagi.
	before := p.Profiles()
	p.stop()
	p = newPC(t, p.dir, p.secrets)
	if after := p.Profiles(); len(after) != 3 || !slices.EqualFunc(before, after, func(x, y Profile) bool { return x.ID == y.ID && x.Note == y.Note && slices.Equal(x.Links, y.Links) }) {
		t.Errorf("%+v, seharusnya %+v", after, before)
	}
	if !p.Links()[0].Profiles {
		t.Error("lupa bahwa Jentera ini mengikuti profil")
	}

	// Profil yang dihapus membawa login-nya, dan Jentera yang dilepas membawa izinnya.
	must(os.MkdirAll(added.Folder(), 0o700))
	must(os.WriteFile(filepath.Join(added.Folder(), "login"), nil, 0o600))
	must(p.RemoveProfile(added.ID))
	if _, err := os.Stat(added.Folder()); !errors.Is(err, os.ErrNotExist) || len(p.Profiles()) != 2 {
		t.Error("profil tidak terhapus:", err, p.Profiles())
	}
	must(p.Unregister("a"))
	for _, left := range p.Profiles() {
		if len(left.Links) != 0 {
			t.Errorf("izin tertinggal: %+v", left)
		}
	}
}

func second(_ Profile, err error) error { return err }

// Aplikasi desktop memakai cara yang sama dengan Jentera untuk memeriksa login.
func TestRunHere(t *testing.T) {
	p := newPC(t, t.TempDir(), &memory{values: map[string]string{}})
	script := `cat; echo "$X"; exit 5`
	if runtime.GOOS == "windows" {
		script = `$input; $env:X; exit 5`
	}
	var out, errs bytes.Buffer
	code := p.Run(t.Context(), Command{Script: script, Env: map[string]string{"X": "nilai"}, Stdin: strings.NewReader("satu\n"), Stdout: &out, Stderr: &errs})
	if got := strings.Fields(out.String()); code != 5 || !slices.Equal(got, []string{"satu", "nilai"}) {
		t.Errorf("%d %q %q", code, out.String(), errs.String())
	}
	if code := p.Run(t.Context(), Command{Argv: []string{"program-yang-tidak-ada"}, Stdout: &out, Stderr: &errs}); code != exitUnknown || errs.Len() == 0 {
		t.Errorf("%d %q", code, errs.String())
	}
}

package agent

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectFolder(t *testing.T) {
	first, second := newJentera(t, "a"), newJentera(t, "b")
	p := linked(t, first, second)
	told := func(j *jentera) string {
		t.Helper()
		out, _, code := j.exec("jentera-info", nil, "")
		var info struct {
			ProjectFolder string `json:"project_folder"`
		}
		if err := json.Unmarshal([]byte(out), &info); err != nil || code != 0 {
			t.Fatal(out, err, code)
		}
		return info.ProjectFolder
	}
	usual := filepath.Join(home(), "projects")
	if got := told(first); got != toWire(usual) || p.ProjectFolder() != usual {
		t.Errorf("bawaan: %s, %s", got, p.ProjectFolder())
	}

	chosen := filepath.Join(t.TempDir(), "Kerja Baru")
	if err := p.SetProjectFolder(chosen); err != nil {
		t.Fatal(err)
	}
	for _, j := range []*jentera{first, second} {
		select {
		case <-j.changed:
		case <-time.After(10 * time.Second):
			t.Fatal("Jentera tidak diberi tahu")
		}
		if got := told(j); got != toWire(chosen) {
			t.Errorf("setelah diganti: %s", got)
		}
	}
	for _, bad := range []string{"projects", home(), filepath.Dir(home()), filepath.VolumeName(home()) + string(filepath.Separator), `\\server\kerja`} {
		if err := p.SetProjectFolder(bad); !errors.Is(err, ErrProjectFolder) {
			t.Errorf("%q diterima: %v", bad, err)
		}
	}

	p.stop()
	again := newPC(t, p.dir, p.secrets)
	if got := again.ProjectFolder(); got != chosen {
		t.Errorf("setelah dibuka lagi: %s", got)
	}
	if err := again.SetProjectFolder(""); err != nil || again.ProjectFolder() != usual {
		t.Error("tidak kembali ke bawaan:", again.ProjectFolder(), err)
	}
}

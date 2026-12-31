package agent

import (
	"cmp"
	"errors"
	"path/filepath"
	"strings"
)

// ErrProjectFolder berarti folder itu tidak bisa dipakai sebagai folder project.
var ErrProjectFolder = errors.New("pilih folder khusus di drive komputer ini, bukan folder home atau folder yang memuatnya")

// ProjectFolder adalah tempat AI menaruh pekerjaannya di komputer ini, sama untuk semua
// Jentera. Foldernya mungkin belum ada; Jentera membuatnya saat dibutuhkan. AI tetap bisa
// membuka folder lain milik akun ini.
func (a *Agent) ProjectFolder() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cmp.Or(a.projects, filepath.Join(home(), "projects"))
}

// SetProjectFolder mengganti tempat untuk pekerjaan baru. Folder yang lama tidak
// dipindahkan. Kosong berarti kembali ke bawaannya.
func (a *Agent) SetProjectFolder(path string) error {
	if path != "" {
		path = filepath.Clean(path)
		// Folder jaringan (\\server\folder) tidak punya bentuk di protokolnya.
		if !filepath.IsAbs(path) || strings.HasPrefix(path, `\\`) || holds(path, home()) {
			return ErrProjectFolder
		}
	}
	a.mu.Lock()
	a.projects = path
	a.changed()
	a.mu.Unlock()
	if err := a.save(); err != nil {
		return err
	}
	a.tellChanged("")
	return nil
}

// holds melaporkan apakah path ada di folder itu, atau folder itu sendiri.
func holds(folder, path string) bool {
	rest, err := filepath.Rel(folder, path)
	return err == nil && rest != ".." && !strings.HasPrefix(rest, ".."+string(filepath.Separator))
}

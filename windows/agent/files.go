package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/pkg/sftp"
)

// files melayani SFTP. Server bawaan pkg/sftp tidak dipakai, karena di Windows ia tidak bisa
// memeriksa "/", tidak mengenali "Access is denied", dan melaporkan junction sebagai file biasa.
type files struct{}

func newFileServer(ch io.ReadWriteCloser) *sftp.RequestServer {
	return sftp.NewRequestServer(ch, sftp.Handlers{FileGet: files{}, FilePut: files{}, FileCmd: files{}, FileList: files{}},
		sftp.WithStartDirectory(toWire(home())))
}

// known mengubah error menjadi kode SFTP yang dikenali Jentera.
func known(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return sftp.ErrSSHFxNoSuchFile
	case errors.Is(err, os.ErrPermission):
		return sftp.ErrSSHFxPermissionDenied
	}
	return err
}

// local menolak path tanpa drive, yang di Windows bergantung pada drive yang sedang aktif.
func local(path string) (string, error) {
	path = fromWire(path)
	if !filepath.IsAbs(path) {
		return "", sftp.ErrSSHFxNoSuchFile
	}
	return path, nil
}

func open(r *sftp.Request, flags int) (*os.File, error) {
	path, err := local(r.Filepath)
	if err != nil {
		return nil, err
	}
	for flag, on := range map[int]bool{os.O_CREATE: r.Pflags().Creat, os.O_TRUNC: r.Pflags().Trunc, os.O_EXCL: r.Pflags().Excl} {
		if on {
			flags |= flag
		}
	}
	f, err := os.OpenFile(path, flags, 0o644)
	return f, known(err)
}

func (files) Fileread(r *sftp.Request) (io.ReaderAt, error)           { return open(r, os.O_RDONLY) }
func (files) Filewrite(r *sftp.Request) (io.WriterAt, error)          { return open(r, os.O_WRONLY) }
func (files) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) { return open(r, os.O_RDWR) }

func (files) Filecmd(r *sftp.Request) error {
	path, err := local(r.Filepath)
	if err != nil {
		return err
	}
	switch r.Method {
	case "Mkdir":
		return known(os.Mkdir(path, 0o755))
	case "Remove", "Rmdir":
		return known(os.Remove(path))
	case "Setstat":
		return known(setstat(path, r))
	case "Rename":
		if target, err := local(r.Target); err != nil {
			return err
		} else if _, err := os.Lstat(target); err == nil {
			return errors.New("tujuan sudah ada")
		}
		return files{}.PosixRename(r)
	}
	return sftp.ErrSSHFxOpUnsupported
}

func setstat(path string, r *sftp.Request) error {
	set, to := r.AttrFlags(), r.Attributes()
	var errs []error
	if set.Size {
		errs = append(errs, os.Truncate(path, int64(to.Size)))
	}
	if set.UidGid {
		errs = append(errs, os.Chown(path, int(to.UID), int(to.GID)))
	}
	if set.Permissions {
		errs = append(errs, os.Chmod(path, to.FileMode()))
	}
	if set.Acmodtime {
		errs = append(errs, os.Chtimes(path, to.AccessTime(), to.ModTime()))
	}
	return errors.Join(errs...)
}

// PosixRename menggantikan file yang sudah ada di tujuan.
func (files) PosixRename(r *sftp.Request) error {
	from, err := local(r.Filepath)
	if err != nil {
		return err
	}
	to, err := local(r.Target)
	if err != nil {
		return err
	}
	return known(os.Rename(from, to))
}

type listing []os.FileInfo

func (l listing) ListAt(to []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	return copy(to, l[offset:]), nil
}

func (files) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if r.Method == "Stat" {
		return stat(r, os.Stat)
	}
	if isRoot(r.Filepath) {
		var l listing
		for _, name := range drives() {
			l = append(l, drive(name))
		}
		return l, nil
	}
	path, err := local(r.Filepath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, known(err)
	}
	defer func() { _ = f.Close() }()
	list, err := f.Readdir(-1)
	if err != nil {
		return nil, known(err)
	}
	for i, info := range list {
		list[i] = describe(filepath.Join(path, info.Name()), info)
	}
	return listing(list), nil
}

func (files) Lstat(r *sftp.Request) (sftp.ListerAt, error) { return stat(r, os.Lstat) }

func stat(r *sftp.Request, f func(string) (os.FileInfo, error)) (sftp.ListerAt, error) {
	if isRoot(r.Filepath) {
		return listing{drive("/")}, nil
	}
	path, err := local(r.Filepath)
	if err != nil {
		return nil, err
	}
	info, err := f(path)
	if err != nil {
		return nil, known(err)
	}
	return listing{describe(path, info)}, nil
}

func (files) Readlink(path string) (string, error) {
	path, err := local(path)
	if err != nil {
		return "", err
	}
	target, err := os.Readlink(path)
	if err != nil {
		return "", known(err)
	}
	if filepath.IsAbs(target) {
		return toWire(target), nil
	}
	return filepath.ToSlash(target), nil
}

// described adalah file yang jenisnya sudah diterjemahkan ke jenis yang dikenal SFTP.
type described struct {
	os.FileInfo
	mode os.FileMode
}

func (d described) Mode() os.FileMode { return d.mode }
func (d described) IsDir() bool       { return d.mode.IsDir() }

// describe menerjemahkan reparse point Windows, yang oleh Go ditandai ModeIrregular: junction
// menjadi symlink, dan yang lain, misalnya milik OneDrive, menjadi file atau folder biasa.
func describe(path string, info os.FileInfo) os.FileInfo {
	mode := info.Mode()
	if mode&os.ModeIrregular == 0 {
		return info
	}
	mode &^= os.ModeIrregular
	if target, err := os.Readlink(path); err == nil && hasDrive(target) {
		mode = mode.Perm() | os.ModeSymlink
	} else if followed, err := os.Stat(path); err == nil && followed.IsDir() {
		mode = mode.Perm() | os.ModeDir
	}
	return described{info, mode}
}

// hasDrive membedakan junction dari mount point volume, yang tujuannya \\?\Volume{...}\.
func hasDrive(target string) bool { return len(target) > 1 && target[1] == ':' }

// isRoot berlaku untuk "/", yang di Windows berisi semua drive.
func isRoot(path string) bool { return path == "/" && runtime.GOOS == "windows" }

// drive adalah satu drive, atau "/".
type drive string

func (d drive) Name() string     { return string(d) }
func (drive) Size() int64        { return 0 }
func (drive) Mode() os.FileMode  { return os.ModeDir | 0o555 }
func (drive) ModTime() time.Time { return time.Unix(0, 0) }
func (drive) IsDir() bool        { return true }
func (drive) Sys() any           { return nil }

package agent

import (
	"io"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

// socketName adalah socket yang dipakai git di terminal untuk meminta login ke Jentera.
func socketName(jenteraID string) string { return jenteraID + ".git.sock" }

// globals menjawab permintaan dari Jentera di luar channel sampai koneksinya putus. Yang
// dikenal hanya streamlocal-forward dari OpenSSH, untuk satu socket milik Jentera itu.
// Permintaan lain ditolak, dan itu cukup untuk keepalive.
func (a *Agent) globals(l *link, conn *ssh.ServerConn, requests <-chan *ssh.Request) {
	var socket net.Listener
	for r := range requests {
		ok := false
		if r.Type == "streamlocal-forward@openssh.com" && socket == nil {
			var p struct{ Path string }
			if ssh.Unmarshal(r.Payload, &p) == nil && p.Path == toWire(home())+"/.jentera/"+socketName(l.saved.ID) {
				var err error
				if socket, err = listen(filepath.Join(home(), ".jentera"), socketName(l.saved.ID)); err == nil {
					ok = true
					go forward(conn, socket, p.Path)
				} else {
					a.o.Logger.Warn("Membuka socket untuk git gagal", "jentera", l.saved.Name, "error", err)
				}
			}
		}
		if r.WantReply {
			_ = r.Reply(ok, nil)
		}
	}
	if socket != nil {
		_ = socket.Close() // sekaligus menghapus filenya
	}
}

// listen membuka socket yang hanya bisa dipakai akun ini.
func listen(dir, name string) (net.Listener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	_ = os.Remove(path) // sisa aplikasi yang berhenti tiba-tiba
	socket, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = socket.Close()
		return nil, err
	}
	return socket, nil
}

// forward meneruskan setiap koneksi ke socket itu ke Jentera.
func forward(conn *ssh.ServerConn, socket net.Listener, path string) {
	for {
		local, err := socket.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = local.Close() }()
			channel, requests, err := conn.OpenChannel("forwarded-streamlocal@openssh.com", ssh.Marshal(struct{ Path, Reserved string }{Path: path}))
			if err != nil {
				return
			}
			defer func() { _ = channel.Close() }()
			go ssh.DiscardRequests(requests)
			go func() {
				_, _ = io.Copy(channel, local)
				_ = channel.CloseWrite() // Jentera tahu bahwa git tidak menunggu lagi
			}()
			_, _ = io.Copy(local, channel)
		}()
	}
}

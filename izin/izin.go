// Package izin adalah protokol permintaan izin sudo antara server dan Jentera.
//
// jentera-sudo mengirim satu baris Request dalam bentuk JSON, lalu Jentera
// membalas satu baris Reply. Tanda tangan mencakup byte permintaan persis seperti
// yang dikirim. Karena itu, jentera-sudo cukup memeriksa tanda tangan terhadap
// permintaannya sendiri: command, server, atau nonce yang berbeda pasti gagal.
package izin

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

// context memisahkan tanda tangan izin dari pemakaian lain kunci yang sama.
const context = "jentera-izin-sudo-v1\n"

// contextTerminal dipakai untuk permintaan dengan Terminal. Jentera yang belum mengenal
// field itu tidak bisa memperingatkan user-nya, jadi tanda tangannya tidak boleh cocok.
const contextTerminal = "jentera-izin-sudo-terminal-v1\n"

// Request berisi semua hal yang menentukan apa yang akan dijalankan.
//
// Satu server bisa dipakai beberapa Jentera dengan versi berbeda, sedangkan
// jentera-sudo yang dipakai bersama adalah yang terbaru. Karena itu, field hanya
// boleh ditambah, tidak dihapus atau diubah artinya, dan Jentera harus mengabaikan
// field yang belum dikenalnya.
type Request struct {
	JenteraID string   `json:"jentera_id"` // Jentera yang dimintai izin
	Nonce     string   `json:"nonce"`      // acak untuk setiap pemanggilan, membuat izin sekali pakai
	ServerID  string   `json:"server_id"`  // dari /etc/jentera/ID/server-id
	User      string   `json:"user"`       // user OS yang meminta
	Exe       string   `json:"exe"`        // program yang dijalankan, symlink sudah diurai
	Argv      []string `json:"argv"`       // command persis seperti yang diketik
	ExpiresAt int64    `json:"expires_at"` // detik Unix menurut jam server
	Reason    string   `json:"reason,omitempty"`
	// SessionID adalah ID sesi Jentera menurut pemanggil, dari JENTERA_SESSION.
	// Pemanggil bisa mengisinya sesuka hati, jadi ini hanya petunjuk.
	SessionID string `json:"session_id,omitempty"`
	// LoginID adalah nomor login SSH asal pemanggil, dibaca bagian root dari kernel
	// (/proc/self/sessionid). Pemanggil tidak bisa menggantinya, tetapi bisa menyuruh
	// proses di login lain, karena semua sesi memakai user OS yang sama. Pakai untuk
	// menandai SessionID yang tidak cocok, jangan sebagai dasar izin. Kosong kalau
	// server tidak mencatatnya. Nomornya mulai lagi setelah reboot.
	LoginID string `json:"login_id,omitempty"`
	// WritableArgs adalah argumen berupa path yang masih bisa diubah User setelah
	// izin diberikan. Ini peringatan untuk layar izin, bukan batas keamanan:
	// path di dalam teks `bash -c` tidak terdeteksi.
	WritableArgs []string `json:"writable_args,omitempty"`
	// Terminal berarti command memegang terminal User. Siapa pun yang bisa mengetik di
	// terminal itu, termasuk AI, memberi input ke program root sampai programnya
	// selesai. Kalau programnya bisa membuka shell, itu sama dengan akses root penuh.
	// Layar izin harus memperingatkannya, dan izin permanen tidak boleh menjawabnya.
	Terminal bool `json:"terminal,omitempty"`
}

type Reply struct {
	Approve   bool   `json:"approve"`
	Signature string `json:"signature,omitempty"`
}

// Sign menandatangani permintaan. terminal adalah Request.Terminal dari permintaan itu,
// dan hanya boleh true kalau user sudah diberi tahu.
func Sign(key ed25519.PrivateKey, request []byte, terminal bool) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, message(request, terminal)))
}

func Verify(key ed25519.PublicKey, request []byte, terminal bool, signature string) bool {
	sig, err := base64.StdEncoding.DecodeString(signature)
	return err == nil && ed25519.Verify(key, message(request, terminal), sig)
}

// ParsePublicKey membaca isi /etc/jentera/ID/izin.pub: 32 byte Ed25519 dalam base64.
func ParsePublicKey(text string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("kunci pemeriksa izin tidak valid")
	}
	return key, nil
}

func message(request []byte, terminal bool) []byte {
	if terminal {
		return append([]byte(contextTerminal), request...)
	}
	return append([]byte(context), request...)
}

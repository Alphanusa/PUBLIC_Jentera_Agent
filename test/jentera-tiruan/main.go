// jentera-tiruan berperan sebagai Jentera di uji coba: membuat kunci, membagikan
// script instalasi lewat link sekali pakai, dan menjawab permintaan izin. Hanya
// untuk test. Kunci dibuat baru setiap kali test berjalan.
package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alphanusa/public_jentera_agent/izin"
)

const dir = "/jentera"

func main() {
	switch os.Args[1] {
	case "keys":
		for _, name := range []string{"izin", "palsu"} {
			pub, key, err := ed25519.GenerateKey(nil)
			check(err)
			check(os.WriteFile(filepath.Join(dir, name+".key"), key, 0o600))
			check(os.WriteFile(filepath.Join(dir, name+".pub"), []byte(base64.StdEncoding.EncodeToString(pub)), 0o644))
		}
	case "serve":
		serve()
	case "relay":
		relay()
	case "trap":
		trap(os.Args[2])
	}
}

// serve membagikan /s/NAMA_USER/TOKEN satu kali per token.
func serve() {
	var mu sync.Mutex
	used := map[string]bool{}
	http.HandleFunc("GET /s/{user}/{token}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		again := used[r.PathValue("token")]
		used[r.PathValue("token")] = true
		mu.Unlock()
		if again {
			http.Error(w, "link sudah dipakai", http.StatusGone)
			return
		}
		script := string(read("install.sh"))
		w.Write([]byte(strings.NewReplacer(
			"@@USER@@", r.PathValue("user"),
			"@@LOGIN_KEY@@", text("login.pub"),
			"@@PERMIT_KEY@@", string(read("izin.pub")),
			"@@SERVER_ID@@", "server-uji",
			"@@VERSION@@", text("versi"),
			"@@JENTERA_ID@@", text("id"),
			"@@JENTERA_NAME@@", "Jentera "+text("id"),
			"@@DOWNLOAD_URL@@", "http://"+r.Host+"/bin/jentera-sudo",
			"@@SHA256_AMD64@@", sum("jentera-sudo-amd64"),
			"@@SHA256_ARM64@@", sum("jentera-sudo-arm64"),
		).Replace(script)))
	})
	http.HandleFunc("GET /install.sh", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(dir, "install.sh"))
	})
	http.HandleFunc("GET /bin/{name}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(filepath.Join(dir, "rusak")); err == nil {
			w.Write([]byte("isi lain"))
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.PathValue("name"))))
	})
	log.Fatal(http.ListenAndServe(":80", nil))
}

// relay menjawab permintaan sesuai isi file mode dan mencatatnya di requests.log.
func relay() {
	key, forged := ed25519.PrivateKey(read("izin.key")), ed25519.PrivateKey(read("palsu.key"))
	path := filepath.Join(dir, "relay.sock")
	os.Remove(path)
	l, err := net.Listen("unix", path)
	check(err)
	logFile, err := os.OpenFile(filepath.Join(dir, "requests.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	check(err)
	for {
		conn, err := l.Accept()
		check(err)
		go func() {
			defer conn.Close()
			line, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				return
			}
			line = bytes.TrimSuffix(line, []byte("\n"))
			var req izin.Request
			if json.Unmarshal(line, &req) != nil {
				return
			}
			logFile.Write(append(line, '\n'))

			reply := izin.Reply{Approve: true, Signature: izin.Sign(key, line, req.Terminal)}
			switch mode := text("mode"); mode {
			case "izinkan":
				check(os.WriteFile(filepath.Join(dir, "last.sig"), []byte(reply.Signature), 0o600))
			case "tolak":
				reply = izin.Reply{}
			case "tanpa-tanda-tangan":
				reply.Signature = ""
			case "kunci-palsu":
				reply.Signature = izin.Sign(forged, line, req.Terminal)
			case "pakai-ulang":
				reply.Signature = string(read("last.sig"))
			case "command-diubah", "server-lain":
				// User menyetujui permintaan yang berbeda dari yang ditunggu server.
				if mode == "server-lain" {
					req.ServerID = "server-lain"
				} else {
					req.Argv = []string{"id"}
				}
				changed, err := json.Marshal(req)
				check(err)
				reply.Signature = izin.Sign(key, changed, req.Terminal)
			case "jentera-lama": // belum mengenal Terminal
				reply.Signature = izin.Sign(key, line, false)
			case "tunda":
				time.Sleep(4 * time.Second)
			case "diam":
				conn.Read(make([]byte, 1)) // sampai server menutup koneksi
				return
			case "selalu":
				// "Selalu izinkan command persis ini": keputusannya ada di Jentera,
				// dan setiap pemanggilan tetap ditandatangani satu per satu.
				_, stopped := os.Stat(filepath.Join(dir, "darurat"))
				if stopped == nil || len(req.WritableArgs) > 0 || !slices.Equal(req.Argv, []string{"touch", "/root/selalu"}) {
					reply = izin.Reply{}
				}
			}
			json.NewEncoder(conn).Encode(reply)
		}()
	}
}

// trap membuka socket yang hanya boleh dipakai root, lalu mencatat kalau ada yang
// tersambung.
func trap(path string) {
	l, err := net.Listen("unix", path)
	check(err)
	check(os.Chmod(path, 0o660))
	_, err = l.Accept()
	check(err)
	check(os.WriteFile(path+".kena", nil, 0o644))
}

func read(name string) []byte {
	data, err := os.ReadFile(filepath.Join(dir, name))
	check(err)
	return data
}

func text(name string) string {
	return strings.TrimSpace(string(read(name)))
}

func sum(name string) string {
	h := sha256.Sum256(read(name))
	return hex.EncodeToString(h[:])
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

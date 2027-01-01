package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitConfig adalah isi GIT_CONFIG_PARAMETERS dari core/server/git.go di repo backend. Tes di
// sini memastikan isinya jalan dengan Git dan curl di Windows.
const gitConfig = `'credential.https://github.com.useHttpPath=true' 'credential.https://github.com.helper=' 'credential.https://github.com.helper=!j() { q=$(cat); ` +
	`own() { printf "%s\n" "$q" | (unset GIT_CONFIG_PARAMETERS; git credential "$1"); }; ` +
	`ask() { printf "%s\n" "$q" | curl -qsNf --noproxy jentera --unix-socket "${USERPROFILE:-$HOME}/.jentera/$JENTERA_ID.git.sock" --data-binary @- "http://jentera/$JENTERA_SESSION/$1" 2>/dev/null; }; ` +
	`case $1 in ` +
	`get) a=$(ask get | while IFS= read -r l; do case $l in "# "*) echo "Jentera: ${l#??}" >&2;; *) printf "%s\n" "$l";; esac; done); ` +
	`case $a in *password=*) printf "%s\n" "$a";; quit=*) ;; ` +
	`*) (GIT_TERMINAL_PROMPT=0; export GIT_TERMINAL_PROMPT; own fill) 2>/dev/null || [ -z "$a" ] || echo "Jentera: $a" >&2;; esac;; ` +
	`store) case $q in *username=x-access-token*) ;; *) own approve;; esac;; ` +
	`erase) case $q in *username=x-access-token*) ask erase;; *) own reject;; esac;; ` +
	`esac; }; j' ` +
	`'alias.github-token=!t() { r=${1:-$(git remote get-url origin)}; printf "protocol=https\nhost=github.com\npath=%s\n\n" "${r#*github.com[:/]}" | git credential fill | sed -n "s/^password=//p"; }; t'`

func quoted(text string) string {
	raw, _ := json.Marshal(text)
	return string(raw)
}

func TestGitSocket(t *testing.T) {
	j := newJentera(t, "git-"+strings.ToLower(t.Name()))
	linked(t, j)
	file := filepath.Join(home(), ".jentera", socketName(j.id))
	for _, other := range []string{"/.ssh/agent.sock", "/.jentera/lain.git.sock"} {
		if socket, err := j.conn().ListenUnix(toWire(home()) + other); err == nil {
			_ = socket.Close()
			t.Error("Agent membuka socket lain:", other)
		}
	}
	socket, err := j.conn().ListenUnix(toWire(home()) + "/.jentera/" + socketName(j.id))
	if err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	serving := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case !strings.Contains(string(body), "host=github.com\n"):
			t.Errorf("%s: %q", r.URL, body)
		case r.URL.Path == "/sesi/get" && strings.Contains(string(body), "path=acme/web"):
			_, _ = io.WriteString(w, "# menunggu izin\n")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(w, "protocol=https\nhost=github.com\nusername=x-access-token\npassword=rahasia\n")
		case strings.Contains(string(body), "path=acme/lama"):
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done() // git dihentikan
			close(gone)
		}
	})}
	go func() { _ = serving.Serve(socket) }()

	env := map[string]string{"JENTERA_ID": j.id, "JENTERA_SESSION": "sesi", "GIT_CONFIG_PARAMETERS": gitConfig, "GIT_TERMINAL_PROMPT": "0"}
	out, stderr, code := j.exec("jentera-run", map[string]any{"argv": []string{"git", "credential", "fill"}, "env": env}, "protocol=https\nhost=github.com\npath=acme/web.git\n\n")
	if !strings.Contains(out, "password=rahasia\n") || !strings.Contains(stderr, "Jentera: menunggu izin") || code != 0 {
		t.Errorf("git credential fill: %q %q %d", out, stderr, code)
	}
	out, stderr, code = j.exec("jentera-run", map[string]any{"argv": []string{"git", "github-token", "acme/web"}, "env": env}, "")
	if strings.TrimSpace(out) != "rahasia" || code != 0 {
		t.Errorf("git github-token: %q %q %d", out, stderr, code)
	}

	curl, err := j.conn().NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := curl.Start(`jentera-run {"argv":["git","github-token","acme/lama"],"env":{"JENTERA_ID":"` + j.id + `","JENTERA_SESSION":"sesi","GIT_CONFIG_PARAMETERS":` + quoted(gitConfig) + `}}`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	_ = curl.Close()
	select {
	case <-gone:
	case <-time.After(20 * time.Second):
		t.Error("Jentera tidak tahu bahwa git sudah berhenti")
	}

	_ = j.conn().Close()
	eventually(t, "socket dihapus", func() bool { _, err := os.Lstat(file); return os.IsNotExist(err) })
}

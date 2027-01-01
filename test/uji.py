#!/usr/bin/env python3
"""Uji script instalasi dan izin sudo di container terisolasi.

Pemakaian: test/uji.py [versi Ubuntu...]    bawaan: 22.04 24.04 26.04
UJI_BAGIAN=utama, dua atau systemd menjalankan satu bagian saja.

Semua container ada di jaringan Docker internal, tanpa akses keluar. Kunci dibuat
baru setiap kali berjalan dan ikut terhapus bersama folder sementaranya.
"""
import json
import os
import pty
import select
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
TIMEOUT = 8  # detik; build asli memakai 10 menit
failures = []


def sh(*args, check=True, **kw):
    r = subprocess.run(args, text=True, errors="replace", stdout=subprocess.PIPE, stderr=subprocess.STDOUT, **kw)
    if check and r.returncode:
        raise RuntimeError(f"{args} gagal ({r.returncode}):\n{r.stdout}")
    return r


class Uji:
    def __init__(self, ubuntu, shares):
        self.ubuntu, self.shares, self.token = ubuntu, shares, 0
        self.image = f"jentera-uji:{ubuntu}"
        self.net = f"jentera-uji-{os.getpid()}"
        self.server = self.net + "-server"
        self.links = {}
        self.use("rumah")

    def use(self, jentera):
        """Memilih Jentera yang dipakai oleh fungsi lain di class ini."""
        self.id, self.share, self.ctl = jentera, self.shares[jentera], f"{self.net}-{jentera}"

    # --- alat bantu ---
    def ok(self, name, passed, detail=""):
        print(f"  {'LULUS' if passed else 'GAGAL'}  {name}", flush=True)
        if not passed:
            failures.append(f"{self.ubuntu}: {name}")
            print("    " + str(detail).strip().replace("\n", "\n    "), flush=True)

    def root(self, script):
        return sh("docker", "exec", self.server, "bash", "-c", script, check=False)

    def ssh(self, command, *opts, user="jentera", key="login", timeout=60):
        return sh("docker", "exec", self.ctl, "ssh", "-n", "-i", f"/jentera/{key}", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
                  "-o", "StrictHostKeyChecking=accept-new", *opts, f"{user}@{self.server}", command,
                  check=False, timeout=timeout)

    def mode(self, name):
        (self.share / "mode").write_text(name)

    def requests(self):
        return [json.loads(x) for x in (self.share / "requests.log").read_text().splitlines()]

    def terminal(self, args, answers, timeout=60, prompts=("[y/N]", "[Y/n]"), enter=b"\n"):
        """Menjalankan args di terminal sungguhan dan menjawab setiap pertanyaan."""
        pid, fd = pty.fork()
        if pid == 0:
            os.execvp(args[0], args)
        out, answers, seen, end = "", list(answers), 0, time.time() + timeout
        while time.time() < end:
            if not select.select([fd], [], [], 0.5)[0]:
                continue
            try:
                data = os.read(fd, 4096)
            except OSError:
                break
            if not data:
                break
            out += data.decode(errors="replace")
            if answers and out[seen:].rstrip().endswith(prompts):
                seen = len(out)
                os.write(fd, answers.pop(0).encode() + enter)
        else:
            os.kill(pid, 9)
            out += "\n(habis waktu)"
        return os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]), out

    def typed(self, command, *answers, timeout=30, prompt=">>", **kw):
        """Mengetik command di terminal SSH, lalu menjawab setiap teks yang diakhiri prompt."""
        return self.terminal(["docker", "exec", "-it", self.ctl, "ssh", "-tt", "-i", "/jentera/login", "-o", "LogLevel=ERROR",
                              f"jentera@{self.server}", command], answers, timeout, (prompt,), **kw)

    def link(self, user="jentera"):
        self.token += 1
        return f"http://{self.ctl}/s/{user}/t{self.token}"

    def install(self, *answers, user="jentera", tty=True):
        cmd = f"set -o pipefail; curl -fsSL {self.link(user)} | sudo bash"
        if tty:
            return self.terminal(["docker", "exec", "-it", "-u", "admin", self.server, "bash", "-c", cmd], answers)
        r = sh("docker", "exec", "-u", "admin", self.server, "setsid", "-w", "bash", "-c", cmd, check=False)
        return r.returncode, r.stdout

    def manage(self, command, *answers):
        """Menjalankan install.sh yang belum diisi, misalnya untuk mencabut."""
        return self.terminal(["docker", "exec", "-it", "-u", "admin", self.server, "bash", "-c",
                              f"set -o pipefail; curl -fsSL http://{self.ctl}/install.sh | sudo bash -s -- {command}"], answers)

    def connect(self):
        """Koneksi SSH milik Jentera yang meneruskan socket izin."""
        self.links[self.id] = subprocess.Popen(
            ["docker", "exec", self.ctl, "sh", "-c",
             "echo $$ > /tmp/ssh.pid; exec ssh -N -i /jentera/login -o BatchMode=yes -o ExitOnForwardFailure=yes "
             f"-o StrictHostKeyChecking=accept-new -R /home/jentera/.jentera/{self.id}.sock:/jentera/relay.sock jentera@{self.server}"])
        for _ in range(50):
            if self.root(f"test -S /home/jentera/.jentera/{self.id}.sock").returncode == 0:
                break
            time.sleep(0.1)
        time.sleep(0.5)

    def disconnect(self):
        sh("docker", "exec", self.ctl, "sh", "-c", "kill $(cat /tmp/ssh.pid)")
        self.links.pop(self.id).wait()

    def denied(self, name, mode):
        """Command tidak boleh jalan dalam mode ini."""
        self.root("rm -f /root/bukti")
        self.mode(mode)
        r = self.ssh("jentera-sudo touch /root/bukti")
        ran = self.root("test -e /root/bukti").returncode == 0
        self.ok(name, r.returncode == 77 and not ran, r.stdout)
        return r

    # --- persiapan ---
    def start(self, *jenteras, systemd=False):
        sh("docker", "network", "create", "--internal", self.net)
        boot = ["--privileged", "--cgroupns=private", "--tmpfs", "/run", "--tmpfs", "/tmp", self.image, "/sbin/init"]
        sh("docker", "run", "-d", "--name", self.server, "--network", self.net, *(boot if systemd else [self.image]))
        for name in jenteras or ("rumah",):
            self.use(name)
            sh("docker", "run", "-d", "--name", self.ctl, "--network", self.net, "-v", f"{self.share}:/jentera", self.image)
            for what in ("serve", "relay"):
                sh("docker", "exec", "-d", self.ctl, "/jentera/jentera-tiruan", what)
        self.use("rumah")
        time.sleep(1)

    def stop(self):
        sh("docker", "rm", "-fv", self.server, *(f"{self.net}-{x}" for x in self.shares), check=False)
        sh("docker", "network", "rm", self.net, check=False)

    # --- kasus uji ---
    def run(self):
        print(f"\nUbuntu {self.ubuntu}: {self.root('sudo --version 2>&1 | head -1; ssh -V 2>&1').stdout.strip()}")
        self.uji_instalasi()
        self.uji_izin()
        self.uji_penolakan()
        self.uji_serangan()
        self.uji_terminal()
        self.uji_ulang()

    def wait_boot(self):
        for _ in range(60):
            if self.root("systemctl is-active ssh.socket ssh.service | grep -qx active").returncode == 0:
                return
            time.sleep(0.5)

    def uji_systemd(self):
        print(" Server dengan systemd")
        self.start(systemd=True)
        time.sleep(3)
        if self.root("true").returncode:
            print("  DILEWATI  systemd versi ini tidak bisa berjalan di container ini (butuh cgroup v2)")
            return
        self.wait_boot()
        code, out = self.install("y")
        self.ok("terpasang", code == 0, out)
        r = self.ssh("id -un")
        self.ok("login langsung berfungsi", r.stdout.strip() == "jentera", r.stdout)
        sh("docker", "restart", self.server)
        self.wait_boot()
        self.connect()
        self.mode("izinkan")
        r = self.ssh("jentera-sudo id -u")
        self.ok("izin sudo berfungsi setelah reboot", r.stdout.strip().endswith("\n0"), r.stdout)

        # Nomor login dari kernel membuka ID sesi yang dipalsukan dari login lain.
        def login(command):
            r = self.ssh(f"cat /proc/self/sessionid; echo; {command}")
            return r.stdout.split()[0], self.requests()[-1]
        id_a, a = login("JENTERA_SESSION=sesi_a jentera-sudo id")
        id_b, b = login("JENTERA_SESSION=sesi_a setsid -w jentera-sudo id")
        self.ok("nomor login sesuai dengan login SSH-nya", a.get("login_id") == id_a and a["session_id"] == "sesi_a", (id_a, a))
        self.ok("ID sesi palsu dari login lain terlihat", id_a != id_b and b.get("login_id") == id_b
                and b["session_id"] == "sesi_a", (id_a, id_b, b))
        id_c, c = login("for v in 0 4294967295; do echo $v > /proc/self/loginuid; echo $v > /proc/self/sessionid; done "
                        "2>/dev/null; jentera-sudo id")
        self.ok("nomor login tidak bisa diganti jentera", c.get("login_id") == id_c, (id_c, c))

    def uji_dua(self):
        print(" Dua Jentera di satu server")
        self.start("rumah", "kantor")
        for name in ("rumah", "kantor"):
            self.use(name)
            self.mode("izinkan")
        self.use("rumah")
        self.install("y")
        files = "sha256sum /etc/jentera/rumah/*"
        before = self.root(files).stdout
        self.connect()

        self.use("kantor")
        code, out = self.install("y")
        self.ok("Jentera kedua ditambahkan tanpa mengubah yang pertama", code == 0 and "rumah  Jentera rumah" in out
                and self.root(files).stdout == before, out)
        self.connect()

        def ask(jentera, command="id -u", key="rumah"):
            self.use(key)
            r = self.ssh(f"JENTERA_ID={jentera} jentera-sudo {command}")
            return r, r.stdout.strip().endswith("\n0")

        def seen():
            return [len((x / "requests.log").read_text().splitlines()) for x in self.shares.values()]
        self.ok("keduanya bisa login dan sudo", ask("rumah")[1] and ask("kantor", key="kantor")[1])
        a = seen()
        ask("rumah")
        b = seen()
        ask("kantor")
        c = seen()
        self.ok("permintaan hanya sampai ke Jentera yang dipilih",
                b == [a[0] + 1, a[1]] and c == [b[0], b[1] + 1], (a, b, c))
        r = self.ssh("jentera-sudo id")
        self.ok("tanpa JENTERA_ID ditolak kalau ada beberapa Jentera", r.returncode == 2 and "JENTERA_ID" in r.stdout, r.stdout)
        r = self.ssh("JENTERA_ID=../jentera/rumah jentera-sudo id; JENTERA_ID=lain jentera-sudo id")
        self.ok("JENTERA_ID yang tidak dikenal ditolak", r.returncode == 1 and "uid=0" not in r.stdout, r.stdout)

        # Permintaan untuk kantor dibelokkan ke rumah, yang menandatanganinya dengan kuncinya sendiri.
        self.ssh("cd ~/.jentera; mv kantor.sock asli; ln -s rumah.sock kantor.sock")
        r, _ = ask("kantor")
        self.ssh("cd ~/.jentera; mv -f asli kantor.sock")
        self.ok("izin dari Jentera lain ditolak", r.returncode == 77 and "tidak cocok" in r.stdout and ask("kantor")[1], r.stdout)

        self.use("rumah")
        code, out = self.install("")
        r = self.root("/usr/local/bin/jentera-sudo --version; grep versi /etc/ssh/sshd_config.d/00-jentera.conf")
        self.ok("Jentera versi lama tidak menurunkan versi yang dipakai bersama", code == 0 and r.stdout.count("0.2.0") == 2
                and ask("rumah")[1] and ask("kantor")[1], out + r.stdout)

        self.use("kantor")
        (self.share / "id").write_text("rumah")
        code, out = self.install("")
        (self.share / "id").write_text("kantor")
        self.ok("ID yang sama dengan kunci berbeda tidak menimpa", code != 0 and "kunci yang berbeda" in out
                and self.root(files).stdout == before, out)

        code, out = self.install("n")
        r, _ = ask("kantor")
        self.ok("sudo bisa dimatikan untuk satu Jentera saja", code == 0 and r.returncode == 1 and ask("rumah")[1], out + r.stdout)
        self.use("kantor")
        self.install("y")

        # Izin kantor baru datang setelah kantor dicabut.
        self.mode("tunda")
        self.use("rumah")
        waiting = subprocess.Popen(["docker", "exec", "-u", "jentera", "-e", "JENTERA_ID=kantor", self.server, "jentera-sudo",
                                    "touch", "/root/dicabut"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        time.sleep(2)
        code, out = self.manage("cabut kantor", "n")
        text = waiting.communicate(timeout=30)[0]
        self.ok("izin dari Jentera yang dicabut selama menunggu ditolak", code == 0 and waiting.returncode == 77
                and "dicabut" in text and self.root("test -e /root/dicabut").returncode != 0, out + text)
        self.ok("jawaban n tidak mengganggu koneksi Jentera lain", self.links["rumah"].poll() is None and ask("rumah")[1])
        self.use("kantor")
        self.ok("key Jentera yang dicabut tidak bisa login", self.ssh("true").returncode == 255)
        code, out = self.manage("cabut kantor")
        self.ok("ID yang tidak terpasang: daftar ditampilkan", code != 0 and "rumah  Jentera rumah" in out, out)

        self.install("y")
        code, out = self.manage("cabut kantor", "")
        for link in self.links.values():
            link.wait(timeout=10)
        self.links.clear()
        self.ok("mencabut dan memutus koneksi yang terbuka", code == 0, out)
        self.use("rumah")
        self.connect()
        r = self.ssh("jentera-sudo id -u")
        self.ok("Jentera lain tersambung lagi dan tetap berfungsi", r.stdout.strip().endswith("\n0"), r.stdout)

        self.ssh("mkdir -p -m 700 ~/.ssh; echo '" + (self.share / "penyusup.pub").read_text().strip()
                 + "' > ~/.ssh/authorized_keys; touch ~/kerja")
        code, out = self.manage("cabut-semua", "")
        self.ok("uninstall penuh: Enter membatalkan", code != 0 and self.ssh("true").returncode == 0, out)
        code, out = self.manage("cabut-semua", "y", "")
        left = self.root("ls /etc/ssh/jentera /etc/ssh/sshd_config.d/00-jentera.conf /etc/sudoers.d/jentera "
                         "/usr/local/bin/jentera-sudo /etc/jentera/rumah")
        self.ok("uninstall penuh: semua akses hilang, file user disimpan", code == 0 and left.stdout.count("cannot access") == 5
                and self.root("test -e /home/jentera/kerja && ! pgrep -u jentera").returncode == 0, out + left.stdout)
        self.ok("uninstall penuh: key yang ditaruh AI tidak bisa login", self.ssh("true", key="penyusup").returncode == 255)
        code, out = self.install("")
        self.ok("bisa dipasang lagi dengan user yang sama", code == 0 and "sudah ada" not in out
                and self.ssh("ls").stdout.strip() == "kerja", out)
        code, out = self.manage("cabut-semua", "y", "y")
        self.ok("uninstall penuh dengan menghapus user", code == 0
                and self.root("id jentera || ls /home/jentera /etc/jentera").stdout.count("cannot access") == 2, out)

    def uji_instalasi(self):
        print(" Instalasi")
        url = self.link()
        cut = self.root(f"curl -fsSL {url} | head -c 6000 | bash; id jentera")
        self.ok("unduhan terpotong tidak mengubah apa pun", "no such user" in cut.stdout, cut.stdout)
        again = self.root(f"curl -fsSL {url}")
        self.ok("link kedua kali ditolak", "410" in again.stdout, again.stdout)

        code, out = self.install(tty=False)
        self.ok("tanpa terminal: terpasang, sudo tidak aktif",
                code == 0 and "Sudo tidak aktif" in out and self.root("ls /etc/sudoers.d/jentera").returncode != 0, out)
        r = self.ssh("id -un; id -Gn; sudo -n true; jentera-sudo id")
        self.ok("jentera masuk dengan public key, tanpa jalan ke sudo",
                r.stdout.startswith("jentera\njentera\n") and "uid=0" not in r.stdout and r.returncode != 0, r.stdout)

        code, out = self.install("")
        self.ok("Enter saja berarti tidak", code == 0 and "Sudo tidak aktif" in out, out)

        (self.share / "rusak").touch()
        code, out = self.install("y")
        (self.share / "rusak").unlink()
        self.ok("jentera-sudo yang isinya berbeda ditolak",
                code != 0 and self.root("ls /etc/sudoers.d/jentera /usr/local/bin/jentera-sudo").returncode != 0, out)

        code, out = self.install("y")
        self.ok("jawaban y dari /dev/tty mengaktifkan sudo", code == 0 and "persetujuan aktif" in out, out)
        r = self.root("stat -c '%U %a %n' /etc/jentera /etc/jentera/* /etc/jentera/rumah/* /etc/sudoers.d/jentera /etc/ssh/jentera "
                      "/etc/ssh/jentera/authorized_keys /etc/ssh/sshd_config.d/00-jentera.conf /usr/local/bin/jentera-sudo")
        self.ok("semua file milik root dan tidak bisa ditulis user lain", r.returncode == 0 and all(
            x.split()[0] == "root" and x.split()[1] in ("755", "644", "440") for x in r.stdout.splitlines()), r.stdout)

    def uji_izin(self):
        print(" Izin yang sah")
        self.connect()
        self.mode("izinkan")
        r = self.ssh("jentera-sudo -r 'cek user' id -u")
        self.ok("disetujui: jalan sebagai root", r.returncode == 0 and r.stdout.strip().endswith("\n0"), r.stdout)
        req = self.requests()[-1]
        self.ok("tanpa JENTERA_SESSION: asal sesi kosong", "session_id" not in req, req)
        self.ssh("JENTERA_SESSION=sesi_1 jentera-sudo -r alasan id")
        named = self.requests()[-1]
        self.ok("ID sesi ikut dikirim", named.get("session_id") == "sesi_1" and named["reason"] == "alasan"
                and named["argv"] == ["id"], named)
        r = self.ssh("JENTERA_SESSION='a b' jentera-sudo id")
        self.ok("ID sesi yang tidak valid ditolak", r.returncode == 2 and self.requests()[-1] == named, r.stdout)
        self.ok("permintaan memuat command, server, user dan alasan", req["argv"] == ["id", "-u"] and req["user"] == "jentera"
                and req["server_id"] == "server-uji" and req["reason"] == "cek user", req)
        r = self.ssh("jentera-sudo bash -c 'exit 7'")
        self.ok("exit code diteruskan", r.returncode == 7, r.stdout)
        r = self.ssh("jentera-sudo printf '%s|' 'a b' '$HOME' '*'")
        self.ok("argumen tidak ditafsirkan ulang", "a b|$HOME|*|" in r.stdout, r.stdout)
        r = self.ssh("jentera-sudo bash -c 'sleep 300 &'", timeout=20)
        self.ok("daemon yang ditinggalkan tidak membuat macet", r.returncode == 0, r.stdout)
        for sig in ("INT", "TERM", "KILL"):
            r = self.ssh(f"timeout -s {sig} 2 jentera-sudo sleep 299; sleep 1; pgrep -xaf 'sleep 299'")
            self.ok(f"SIG{sig} ke pemanggil menghentikan command root", r.returncode == 1, r.stdout)
        self.terminal(["docker", "exec", "-it", self.ctl, "ssh", "-tt", "-i", "/jentera/login", f"jentera@{self.server}",
                       "jentera-sudo sleep 299"], [], timeout=3)
        started = self.root("pgrep -xaf 'sleep 299'").returncode == 0
        sh("docker", "exec", self.ctl, "pkill", "-KILL", "-f", "^ssh -tt")
        r = self.root("sleep 1; pgrep -xaf 'sleep 299'")
        self.ok("terminal ditutup menghentikan command root", started and r.returncode == 1, r.stdout)

        self.mode("selalu")
        n = len(self.requests())
        two = [self.ssh("jentera-sudo touch /root/selalu").returncode for _ in range(2)]
        self.ok("selalu izinkan: tetap meminta izin setiap kali", two == [0, 0] and len(self.requests()) == n + 2, two)
        self.ok("selalu izinkan: command lain ditolak", self.ssh("jentera-sudo touch /root/lain").returncode == 77)
        (self.share / "darurat").touch()
        self.ok("tombol darurat menahan command yang selalu diizinkan",
                self.ssh("jentera-sudo touch /root/selalu").returncode == 77)
        (self.share / "darurat").unlink()

    def uji_penolakan(self):
        print(" Penolakan")
        self.mode("izinkan")
        self.ssh("jentera-sudo touch /root/bukti")
        self.denied("ditolak user", "tolak")
        self.denied("tanpa tanda tangan", "tanpa-tanda-tangan")
        self.denied("tanda tangan dari kunci lain", "kunci-palsu")
        self.denied("izin untuk command lain", "command-diubah")
        self.denied("izin untuk server lain", "server-lain")
        self.denied("izin lama untuk command yang sama dipakai ulang", "pakai-ulang")
        start = time.time()
        self.denied(f"tidak dijawab sampai batas waktu ({TIMEOUT} detik)", "diam")
        self.ok("batas waktu tepat", TIMEOUT - 1 <= time.time() - start <= TIMEOUT + 3, time.time() - start)

        self.disconnect()
        self.denied("Jentera terputus sampai batas waktu", "izinkan")
        # Socket lama masih tertinggal; koneksi baru harus bisa menggantinya.
        self.root("rm -f /root/bukti")
        waiting = subprocess.Popen(["docker", "exec", self.ctl, "ssh", "-n", "-i", "/jentera/login", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
                                    f"jentera@{self.server}", "jentera-sudo touch /root/bukti"],
                                   stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        time.sleep(2)
        self.connect()
        out = waiting.communicate(timeout=30)[0]
        self.ok("tersambung lagi sebelum batas waktu: permintaan dilanjutkan",
                waiting.returncode == 0 and self.root("test -e /root/bukti").returncode == 0, out)

        self.mode("diam")
        waiting = subprocess.Popen(["docker", "exec", self.ctl, "ssh", "-n", "-i", "/jentera/login", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
                                    f"jentera@{self.server}", "jentera-sudo touch /root/putus"],
                                   stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        time.sleep(2)
        self.disconnect()
        out = waiting.communicate(timeout=30)[0]
        self.ok("SSH putus saat menunggu: tidak dijalankan",
                waiting.returncode == 77 and self.root("test -e /root/putus").returncode != 0, out)
        self.connect()

    def uji_serangan(self):
        print(" Percobaan melewati batas sebagai user jentera")
        self.mode("izinkan")
        r = self.ssh("for f in /usr/local/bin/jentera-sudo /etc/sudoers.d/jentera /etc/jentera/rumah/izin.pub /etc/jentera/rumah/server-id "
                     "/etc/ssh/jentera/authorized_keys /etc/ssh/sshd_config.d/00-jentera.conf; do "
                     "(echo x >> $f) 2>/dev/null && echo TERTULIS $f; mv $f $f.x 2>/dev/null && echo PINDAH $f; "
                     "rm -f $f 2>/dev/null && echo HAPUS $f; done; true")
        self.ok("tidak bisa mengubah, memindah atau menghapus file root", r.stdout.strip() == "", r.stdout)

        self.ssh("mkdir -p -m 700 ~/.ssh; cat > ~/.ssh/authorized_keys <<< '"
                 + (self.share / "penyusup.pub").read_text().strip() + "'; chmod 600 ~/.ssh/authorized_keys")
        r = self.ssh("id", key="penyusup")
        self.ok("key tambahan di ~/.ssh tidak bisa dipakai login", r.returncode == 255 and "Permission denied" in r.stdout, r.stdout)
        self.ok("sudo langsung ditolak", self.ssh("sudo -n id").returncode != 0 and self.ssh("sudo -n bash -c id").returncode != 0)
        r = self.ssh("true", "-o", "ExitOnForwardFailure=yes", "-R", "127.0.0.1:9999:127.0.0.1:22")
        self.ok("penerusan port TCP dari server ditolak", r.returncode != 0, r.stdout)
        r = sh("docker", "exec", self.ctl, "sh", "-c", "timeout 5 ssh -i /jentera/login -o BatchMode=yes "
               f"-W 127.0.0.1:22 jentera@{self.server} </dev/null", check=False)
        self.ok("penerusan port TCP ke server ditolak", "SSH-2.0" not in r.stdout and "prohibited" in r.stdout, r.stdout)

        n = len(self.requests())
        r = self.ssh("printf '#!/bin/sh\\nid\\n' > ~/x; chmod +x ~/x; jentera-sudo ~/x")
        self.ok("program yang bisa diubah jentera ditolak sebelum meminta izin",
                r.returncode == 1 and "bisa diubah" in r.stdout and len(self.requests()) == n, r.stdout)
        r = self.ssh("mkdir -p ~/bin; cp ~/x ~/bin/id; PATH=$HOME/bin:$PATH jentera-sudo id -u")
        self.ok("PATH pemanggil diabaikan", r.stdout.strip().endswith("\n0"), r.stdout)
        self.ssh("jentera-sudo bash /home/jentera/x; jentera-sudo ls --color=never --ignore=/home/jentera/x /etc/hostname")
        a, b = self.requests()[-2:]
        self.ok("argumen yang bisa diubah jentera diberi tanda", a.get("writable_args") == ["/home/jentera/x"]
                and b.get("writable_args") == ["--ignore=/home/jentera/x"], (a, b))
        r = self.ssh("echo 'touch /root/stdin' | jentera-sudo bash")
        self.ok("isi stdin tidak ikut dijalankan", r.returncode == 0 and self.root("test -e /root/stdin").returncode != 0, r.stdout)
        r = self.ssh("cd /tmp; umask 0; LD_PRELOAD=/tmp/x.so BASH_ENV=/home/jentera/x FOO=1 jentera-sudo bash -c 'pwd; umask; env'")
        self.ok("environment, folder kerja dan umask pemanggil diabaikan", "\n/\n0022\n" in r.stdout
                and not any(x in r.stdout for x in ("FOO", "LD_PRELOAD", "BASH_ENV", "SUDO_")), r.stdout)
        big = "jentera-sudo bash -c 'head -c 9000 /dev/zero > /root/besar && stat -c %s /root/besar'"
        r = self.ssh(f"ulimit -S -f 1; {big}")
        self.ok("ulimit pemanggil tidak memotong tulisan root", r.stdout.strip().endswith("\n9000"), r.stdout)
        # Melepas hard limit butuh CAP_SYS_RESOURCE, yang tidak ada di container ini.
        self.root("rm /root/besar")
        r = self.ssh(f"ulimit -f 1; {big}")
        self.ok("hard limit yang tidak bisa dilepas: command tidak dijalankan",
                r.returncode == 1 and self.root("test -e /root/besar").returncode != 0, r.stdout)
        r = self.ssh("jentera-sudo printf '\\xff'; jentera-sudo printf $'\\xff'")
        self.ok("argumen bukan UTF-8 ditolak", r.returncode == 2, r.stdout)
        r = self.ssh("jentera-sudo ls /proc/self/fd")
        self.ok("file descriptor pemanggil tidak bocor", {"0", "1", "2", "3"} == set(r.stdout.split("\n")[1:-1]), r.stdout)

        code, out = self.terminal(["docker", "exec", "-it", self.ctl, "ssh", "-t", "-i", "/jentera/login",
                                   f"jentera@{self.server}",
                                   "jentera-sudo bash -c 'tty; test -t 1 || echo BUKAN-TTY; (: </dev/tty) || echo TANPA-TTY'"], [])
        self.ok("command root tidak memegang terminal pemanggil", "BUKAN-TTY" in out and "TANPA-TTY" in out, out)

        # Socket di home diganti symlink ke socket yang hanya boleh dibuka root.
        sh("docker", "cp", str(self.share / "jentera-tiruan"), f"{self.server}:/root/")
        self.root("mkdir -p /run/rahasia")
        sh("docker", "exec", "-d", self.server, "/root/jentera-tiruan", "trap", "/run/rahasia/s")
        r = self.ssh(f"mv ~/.jentera/{self.id}.sock ~/.jentera/{self.id}.sock.asli; ln -s /run/rahasia/s ~/.jentera/{self.id}.sock; jentera-sudo id; mv -f ~/.jentera/{self.id}.sock.asli ~/.jentera/{self.id}.sock")
        self.ok("symlink socket tidak membuka socket milik root",
                "uid=0" not in r.stdout and self.root("test -S /run/rahasia/s && ! test -e /run/rahasia/s.kena").returncode == 0,
                r.stdout)

        self.root("chown jentera /etc/jentera/rumah/izin.pub")
        r = self.ssh("jentera-sudo id")
        self.ok("permission kunci berubah: izin ditahan", r.returncode == 1 and "ditahan" in r.stdout, r.stdout)
        self.root("chown root /etc/jentera/rumah/izin.pub")

    def uji_terminal(self):
        print(" Command interaktif dengan -t")
        self.mode("izinkan")
        ask = "stty -echo; printf \"Password>>\"; read x; stty echo; echo; echo \"$x\" | tr a-z A-Z; id -u; pwd; umask; env"
        code, out = self.typed(f"cd /tmp; umask 0; FOO=1 BASH_ENV=/home/jentera/x TERM=xterm-256color jentera-sudo -t sh -c '{ask}; exit 7'", "rahasia")
        self.ok("program bisa bertanya, dan password tidak tampil", code == 7 and "RAHASIA\r\n0\r\n/\r\n0022" in out
                and "rahasia" not in out, out)
        self.ok("environment tetap bersih, kecuali TERM", "TERM=xterm-256color" in out
                and not any(x in out for x in ("FOO", "BASH_ENV", "SUDO_")), out)
        req = self.requests()[-1]
        self.ssh("jentera-sudo id")
        self.ok("permintaan menyebut terminalnya", req.get("terminal") is True and "terminal" not in self.requests()[-1], req)
        code, out = self.typed("TERM=../x jentera-sudo -t sh -c 'echo [$TERM]; ls /proc/self/fd | tr \"\\n\" .'")
        self.ok("TERM yang aneh dibuang, file descriptor tidak bocor", "../x" not in out and "0.1.2.3." in out, out)
        code, out = self.typed("jentera-sudo -t bash --norc --noediting", "id -u; tty", "exit 5", prompt="#")
        self.ok("shell root interaktif berjalan", code == 5 and "\r\n0\r\n/dev/pts/" in out and "job control" not in out, out)

        # docker sungguhan tidak ada di container ini.
        self.root("printf '#!/bin/sh\\ntest -t 0 && echo ADA-TTY || echo TANPA-TTY\\n' > /usr/local/bin/docker; chmod 755 /usr/local/bin/docker")
        out = [self.typed(f"jentera-sudo docker run {x} ntfy user hash")[1] for x in ("--rm -it", "-d -it", "--rm")]
        self.ok("docker run -it otomatis memakai terminal", ["ADA-TTY" in x for x in out] == [True, False, False], out)
        self.ok("docker run -it tanpa terminal: seperti biasa", "TANPA-TTY" in self.ssh("jentera-sudo docker run -it ntfy").stdout)
        self.root("rm /usr/local/bin/docker")

        n = len(self.requests())
        r = self.ssh("jentera-sudo -t id")
        self.ok("-t tanpa terminal ditolak sebelum meminta izin", r.returncode == 2 and len(self.requests()) == n, r.stdout)
        for name, mode, text in (("ditolak user", "tolak", "ditolak di Jentera"), ("Jentera yang belum mengenal -t", "jentera-lama", "perbarui"),
                                 ("tanda tangan dari kunci lain", "kunci-palsu", "tidak cocok"), ("izin lama dipakai ulang", "pakai-ulang", "tidak cocok")):
            self.mode(mode)
            code, out = self.typed("jentera-sudo -t touch /root/terminal")
            self.ok(f"-t: {name}", code == 77 and text in out and self.root("test -e /root/terminal").returncode != 0, out)

        self.mode("diam")
        n = len(self.requests())
        code, out = self.typed("sh -c \"trap : INT; printf '>>'; jentera-sudo -t touch /root/terminal; echo kode-\\$?\"", "\x03", enter=b"")
        self.ok("-t: Ctrl+C saat menunggu membatalkan", "kode-77" in out or "kode-130" in out, out)
        self.mode("izinkan")
        code, out = self.typed("jentera-sudo -t sh -c 'trap \"echo DITANGKAP\" INT; printf \">>\"; sleep 5; echo lanjut'", "\x03", enter=b"")
        self.ok("-t: Ctrl+C sampai ke program", "DITANGKAP" in out and "lanjut" in out, out)
        self.typed("jentera-sudo -t sleep 298", timeout=3)
        started = self.root("pgrep -xaf 'sleep 298'").returncode == 0
        sh("docker", "exec", self.ctl, "pkill", "-KILL", "-f", "^ssh -tt")
        r = self.root("sleep 1; pgrep -xaf 'sleep 298'")
        self.ok("-t: terminal ditutup menghentikan command root", started and r.returncode == 1, r.stdout)

    def uji_ulang(self):
        print(" Menjalankan ulang script")
        snapshot = ("cd /; find /etc/jentera /etc/ssh/jentera /etc/ssh/sshd_config.d /etc/sudoers.d /usr/local/bin -type f "
                    "| sort | xargs sha256sum; id jentera; getent shadow jentera")
        before = self.root(snapshot).stdout
        code, out = self.install("")
        self.ok("hasilnya sama dan sudo tetap aktif", code == 0 and self.root(snapshot).stdout == before, out)
        code, out = self.install(tty=False)
        self.ok("tanpa terminal: pengaturan dipertahankan", code == 0 and self.root(snapshot).stdout == before, out)
        self.ok("izin masih berfungsi", self.ssh("jentera-sudo id -u").stdout.strip().endswith("\n0"))

        code, out = self.install(user="lain")
        self.ok("username kedua ditolak", code != 0 and "sudah memakai" in out and self.root("id lain").returncode != 0, out)

        code, out = self.install("n")
        r = self.ssh("jentera-sudo id; sudo -n /usr/local/bin/jentera-sudo id")
        self.ok("jawaban n mencabut sudo", code == 0 and r.returncode != 0 and "uid=0" not in r.stdout, out + r.stdout)

        # Symlink di home tidak boleh mengarahkan root ke folder lain.
        self.disconnect()
        self.ssh("rm -rf ~/.jentera; ln -s /etc/cron.d ~/.jentera")
        self.install("")
        r = self.root("stat -c '%U %a' /etc/cron.d")
        self.ok("symlink di home tidak mengubah folder root", r.stdout.strip() == "root 755", r.stdout)

        # Mulai dari awal: username yang sudah ada dan pengaturan server yang bentrok.
        self.root("rm -rf /etc/jentera /etc/ssh/jentera /etc/ssh/sshd_config.d/00-jentera.conf; "
                  "useradd -m -G sudo ai-dev; groupadd -f docker; usermod -aG docker ai-dev")
        state = "ls -R /etc/ssh; test -e /etc/jentera && echo ada; id ai-dev; getent shadow ai-dev"
        before = self.root(state).stdout
        key = (self.share / "penyusup.pub").read_text().strip()
        self.root(f"install -d -m 700 -o ai-dev ~ai-dev/.ssh; echo '{key}' > ~ai-dev/.ssh/authorized_keys; "
                  "chown ai-dev ~ai-dev/.ssh/authorized_keys; chmod 600 ~ai-dev/.ssh/authorized_keys; echo ai-dev:rahasia | chpasswd")
        before = self.root(state).stdout
        code, out = self.install("", user="ai-dev")
        self.ok("username lama: diperingatkan, Enter membatalkan tanpa perubahan",
                code != 0 and "sudo docker" in out and self.root(state).stdout == before, out)
        code, out = self.install("y", "", user="ai-dev")
        r = self.ssh("id -un", user="ai-dev")
        self.ok("username lama: jawaban y melanjutkan", code == 0 and r.stdout.strip() == "ai-dev", out + r.stdout)
        account = "id ai-dev; getent shadow ai-dev; getent passwd ai-dev; sha256sum ~ai-dev/.ssh/authorized_keys"
        self.ok("username lama: password, grup dan key lamanya tetap",
                self.ssh("id -un", user="ai-dev", key="penyusup").stdout.strip() == "ai-dev"
                and self.root("id ai-dev; getent shadow ai-dev").stdout.strip() in before, before)
        self.ok("aturan sudo lain diperingatkan", "tidak lewat persetujuan:" in out, out)

        before = self.root(account).stdout
        code, out = self.manage("cabut-semua", "y")
        self.ok("uninstall penuh tidak menghapus user yang bukan buatan Jentera", code == 0 and self.root(account).stdout == before
                and self.root("ls /etc/jentera /etc/ssh/jentera /etc/sudoers.d/jentera").stdout.count("cannot access") == 3
                and self.ssh("true", user="ai-dev").returncode == 255
                and self.ssh("id -un", user="ai-dev", key="penyusup").stdout.strip() == "ai-dev", out)

        self.root("echo -e 'Match all\\n AuthorizedKeysFile .ssh/authorized_keys' > /etc/ssh/sshd_config.d/00-aaa.conf")
        code, out = self.install("y", "")
        self.ok("pengaturan SSH yang bentrok terdeteksi dan dikembalikan", code != 0 and "dikembalikan" in out
                and self.root("ls /etc/ssh/sshd_config.d/00-jentera.conf").returncode != 0, out)


def main():
    part = os.environ.get("UJI_BAGIAN")
    versions = sys.argv[1:] or ["22.04", "24.04", "26.04"]
    base = Path(tempfile.mkdtemp(prefix="jentera-uji-"))
    base.chmod(0o755)
    # Dua Jentera dengan kunci sendiri. Versi keduanya berbeda, untuk menguji pembaruan.
    shares = {"rumah": base / "rumah", "kantor": base / "kantor"}
    env = {**os.environ, "CGO_ENABLED": "0"}
    try:
        for (name, share), version in zip(shares.items(), ("0.1.0", "0.2.0")):
            share.mkdir()
            flags = ["-trimpath", "-ldflags", f"-s -w -X main.timeout={TIMEOUT}s -X main.version={version}"]
            for arch in ("amd64", "arm64"):
                sh("go", "build", *flags, "-o", str(share / f"jentera-sudo-{arch}"), "./cmd/jentera-sudo",
                   cwd=ROOT, env={**env, "GOARCH": arch})
            sh("go", "build", "-o", str(share / "jentera-tiruan"), "./test/jentera-tiruan", cwd=ROOT, env=env)
            shutil.copy(ROOT / "install.sh", share)
            (share / "id").write_text(name)
            (share / "versi").write_text(version)
        for version in versions:
            build = ["docker", "build", "-q", "--build-arg", f"UBUNTU={version}", "-t", f"jentera-uji:{version}"]
            if proxy := os.environ.get("UJI_APT_PROXY"):
                build += ["--network", "host", "--build-arg", f"APT_PROXY={proxy}", "--secret", f"id=ca,src={os.environ['UJI_APT_CA']}"]
            sh(*build, str(ROOT / "test"))
            uji = Uji(version, shares)
            tools = ("cd /jentera && rm -f login* penyusup* requests.log && ./jentera-tiruan keys && "
                     "ssh-keygen -qt ed25519 -N '' -C jentera -f login && ssh-keygen -qt ed25519 -N '' -C penyusup -f penyusup")
            for share in shares.values():
                # Ditulis dari host, supaya user bukan root bisa mengubahnya selama uji.
                (share / "mode").write_text("izinkan")
                sh("docker", "run", "--rm", "--network", "none", "-v", f"{share}:/jentera", uji.image, "sh", "-c", tools)
            try:
                if part in (None, "utama"):
                    uji.start()
                    uji.run()
                    uji.stop()
                if part in (None, "dua"):
                    uji.uji_dua()
                    uji.stop()
                if part in (None, "systemd"):
                    uji.uji_systemd()
            finally:
                if os.environ.get("UJI_SIMPAN"):
                    print("Container dibiarkan:", uji.net)
                else:
                    uji.stop()
    finally:
        if not os.environ.get("UJI_SIMPAN"):
            shutil.rmtree(base, ignore_errors=True)
    print(f"\n{len(failures)} gagal" if failures else "\nSemua lulus")
    for f in failures:
        print(" -", f)
    sys.exit(bool(failures))


main()

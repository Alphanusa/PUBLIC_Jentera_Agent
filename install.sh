#!/bin/bash
# Script instalasi Jentera. File ini adalah template: Jentera mengisi @@...@@
# untuk satu server, lalu user menjalankannya dengan
#
#   curl -fsSL https://jentera.contoh.id/s/TOKEN | sudo bash
#
# Seluruh isi ada di dalam fungsi, sehingga unduhan yang terpotong tidak
# menjalankan apa pun.
set -euo pipefail
umask 022
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

NAME='@@USER@@'
LOGIN_KEY='@@LOGIN_KEY@@'
PERMIT_KEY='@@PERMIT_KEY@@'
SERVER_ID='@@SERVER_ID@@'
VERSION='@@VERSION@@'
DOWNLOAD_URL='@@DOWNLOAD_URL@@'
SHA256_AMD64='@@SHA256_AMD64@@'
SHA256_ARM64='@@SHA256_ARM64@@'

ETC=/etc/jentera
KEYS=/etc/ssh/jentera/authorized_keys
SSHD_CONF=/etc/ssh/sshd_config.d/00-jentera.conf
SUDOERS=/etc/sudoers.d/jentera
HELPER=/usr/local/bin/jentera-sudo

say() { printf '%s\n' "$*"; }
die() { printf 'GAGAL: %s\n' "$*" >&2; exit 1; }

# confirm PERTANYAAN BAWAAN. Stdin dipakai oleh pipe dari curl, jadi jawaban dibaca
# dari terminal. Tanpa terminal, jawabannya adalah BAWAAN.
confirm() {
  local answer='' hint='[y/N]'
  [ "$2" = y ] && hint='[Y/n]'
  if ! (: </dev/tty) 2>/dev/null; then
    say "$1 $hint tidak ada terminal, memakai jawaban bawaan"
    [ "$2" = y ]
    return
  fi
  printf '%s %s ' "$1" "$hint" >/dev/tty
  IFS= read -r answer </dev/tty || answer=''
  case "${answer:-$2}" in [yY]|[yY][aA]) return 0 ;; *) return 1 ;; esac
}

# put MODE FILE menulis stdin ke FILE secara atomik sebagai milik root.
put() {
  local tmp
  tmp="$(mktemp "$2.XXXXXX")"
  cat >"$tmp"
  chown root:root "$tmp"
  chmod "$1" "$tmp"
  mv -f "$tmp" "$2"
}

powerful_groups() {
  id -nG "$NAME" | tr ' ' '\n' |
    grep -xE 'root|sudo|admin|wheel|docker|podman|lxd|incus|incus-admin|libvirt|disk|shadow' | paste -sd ' ' || true
}

prepare_user() {
  [[ "$NAME" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "username $NAME tidak valid"
  local managed='' groups
  [ -f "$ETC/user" ] && managed="$(cat "$ETC/user")"
  if [ -n "$managed" ] && [ "$managed" != "$NAME" ]; then
    die "server ini sudah memakai user $managed untuk Jentera"
  fi

  if id "$NAME" >/dev/null 2>&1; then
    [ "$(id -u "$NAME")" -ne 0 ] || die "$NAME adalah root"
    groups="$(powerful_groups)"
    if [ -n "$groups" ]; then
      say "PERINGATAN: user $NAME anggota grup $groups."
      say "AI bisa memakai akses itu tanpa persetujuanmu di Jentera."
    fi
    if [ -z "$managed" ] || [ -n "$groups" ]; then
      say "User $NAME sudah ada. Belum ada yang diubah di server."
      confirm "Tetap pakai $NAME?" n || die "dibatalkan, tidak ada yang diubah"
    fi
  else
    useradd --create-home --user-group --shell /bin/bash "$NAME"
    # '*' berarti tidak punya password. Bawaan '!' dianggap akun terkunci oleh sshd
    # yang tidak memakai PAM.
    usermod --password '*' "$NAME"
    say "User $NAME dibuat, tanpa password"
  fi
  install -d -o root -g root -m 755 "$ETC"
  say "$NAME" | put 644 "$ETC/user"

  # Folder socket dibuat dengan hak user itu sendiri. Kalau root yang membuatnya,
  # symlink di home bisa mengarahkan root ke folder lain.
  runuser -u "$NAME" -- mkdir -p -m 700 "$(getent passwd "$NAME" | cut -d: -f6)/.jentera"
}

reload_sshd() {
  local unit
  if [ -d /run/systemd/system ]; then
    for unit in ssh sshd; do
      # Dengan ssh.socket, service yang belum jalan membaca pengaturan baru nanti.
      if systemctl is-active --quiet "$unit.service"; then systemctl reload "$unit.service"; return; fi
    done
  elif [ -f /run/sshd.pid ]; then
    kill -HUP "$(cat /run/sshd.pid)"
  fi
}

# Memeriksa hasil akhir, karena pengaturan lain di server bisa menang atas milik kita.
check_sshd() {
  local effective want
  sshd -t || return 1
  effective="$(sshd -T -C "user=$NAME,host=localhost,addr=127.0.0.1")" || return 1
  for want in "authorizedkeysfile $KEYS" 'authenticationmethods publickey' 'pubkeyauthentication yes' \
    'authorizedkeyscommand none' 'trustedusercakeys none' 'permituserrc no' 'allowtcpforwarding remote' \
    'permitlisten none' 'allowstreamlocalforwarding remote' 'streamlocalbindunlink yes'; do
    grep -qixF "$want" <<<"$effective" || { say "Pengaturan SSH tidak berlaku: $want"; return 1; }
  done
  if grep -qiE '^(allow|deny)(users|groups) ' <<<"$effective"; then
    say "PERINGATAN: sshd membatasi user yang boleh masuk. Pastikan $NAME diizinkan."
  fi
}

setup_ssh() {
  local backup=''
  install -d -o root -g root -m 755 /etc/ssh/jentera /etc/ssh/sshd_config.d
  say "$LOGIN_KEY" | put 644 "$KEYS"
  [ -f "$SSHD_CONF" ] && backup="$(cat "$SSHD_CONF")"
  put 644 "$SSHD_CONF" <<CONF
# Dipasang oleh Jentera.
Match User $NAME
    AuthorizedKeysFile $KEYS
    AuthorizedKeysCommand none
    TrustedUserCAKeys none
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PermitUserRC no
    AllowAgentForwarding no
    X11Forwarding no
    # OpenSSH menolak penerusan socket kalau AllowTcpForwarding bernilai no, jadi
    # port TCP ditutup lewat PermitListen.
    AllowTcpForwarding remote
    PermitListen none
    AllowStreamLocalForwarding remote
    StreamLocalBindUnlink yes
CONF
  install -d -m 755 /run/sshd
  if ! check_sshd; then
    if [ -n "$backup" ]; then say "$backup" | put 644 "$SSHD_CONF"; else rm -f "$SSHD_CONF"; fi
    die "pengaturan SSH dikembalikan seperti semula"
  fi
  reload_sshd
  say "Kunci login dipasang, milik root"
}

ask_sudo() {
  say ''
  say 'PERINGATAN: izin sudo'
  say 'Kalau aktif, AI bisa meminta command dijalankan sebagai root.'
  say 'Command yang kamu setujui berkuasa penuh atas server ini.'
  say 'Permintaan bisa kamu setujui di aplikasi web Jentera.'
  say 'Tanpa persetujuanmu, command tidak dijalankan.'
  say ''
  if [ -f "$SUDOERS" ]; then
    confirm 'Sudo lewat persetujuan sedang aktif. Tetap aktifkan?' y
  else
    confirm 'Aktifkan sudo lewat persetujuan?' n
  fi
}

enable_sudo() {
  local arch sha tmp
  if ! command -v sudo >/dev/null || ! command -v visudo >/dev/null; then die "sudo belum terpasang di server ini"; fi
  case "$(uname -m)" in
    x86_64) arch=amd64 sha="$SHA256_AMD64" ;;
    aarch64) arch=arm64 sha="$SHA256_ARM64" ;;
    *) die "arsitektur $(uname -m) belum didukung" ;;
  esac
  tmp="$(mktemp "$HELPER.XXXXXX")"
  if ! curl -fsSL "$DOWNLOAD_URL-$arch" -o "$tmp" || ! sha256sum --check --status <<<"$sha  $tmp"; then
    rm -f "$tmp"
    die "jentera-sudo gagal diunduh atau isinya tidak cocok, sudo tidak diubah"
  fi
  chown root:root "$tmp"
  chmod 755 "$tmp"
  mv -f "$tmp" "$HELPER"
  say "$PERMIT_KEY" | put 644 "$ETC/izin.pub"
  say "$SERVER_ID" | put 644 "$ETC/server-id"

  # Aturan ini dipasang terakhir, setelah semua yang dibutuhkannya siap.
  tmp="$(mktemp)"
  say "$NAME ALL=(root) NOPASSWD: $HELPER" >"$tmp"
  visudo -cf "$tmp" >/dev/null || { rm -f "$tmp"; die "aturan sudo tidak valid"; }
  put 440 "$SUDOERS" <"$tmp"
  rm -f "$tmp"
  say 'Sudo lewat persetujuan aktif'
}

disable_sudo() {
  rm -f "$SUDOERS" "$HELPER" "$ETC/izin.pub" "$ETC/server-id"
  say 'Sudo tidak aktif'
}

# Aturan lain di server, misalnya untuk semua user, akan melewati persetujuan.
warn_other_sudo() {
  local rules
  command -v sudo >/dev/null || return 0
  rules="$(sudo -n -l -U "$NAME" 2>/dev/null | grep -E '^[[:space:]]+\(' | grep -vF "NOPASSWD: $HELPER" || true)"
  [ -z "$rules" ] || say "PERINGATAN: $NAME punya aturan sudo lain yang tidak lewat persetujuan:"$'\n'"$rules"
}

main() {
  exec </dev/null
  [ "$(id -u)" -eq 0 ] || die "jalankan dengan sudo"
  command -v sshd >/dev/null || die "OpenSSH server belum terpasang"
  prepare_user
  setup_ssh
  if ask_sudo; then enable_sudo; else disable_sudo; fi
  warn_other_sudo
  say "$VERSION" | put 644 "$ETC/versi"
  say ''
  say 'Cocokkan fingerprint ini di Jentera sebelum menekan Connect:'
  local key
  for key in /etc/ssh/ssh_host_*_key.pub; do ssh-keygen -lf "$key"; done
  say "Selesai, versi $VERSION"
}

main "$@"; exit
